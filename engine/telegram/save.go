package telegram

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/rclone/rclone/fs"
	bolt "go.etcd.io/bbolt"
)

// Without the index nobody can put the files together, so an encrypted copy of it is always in the channel too.
const (
	keptIndexes = 5
	indexName   = "index-"
)

func seal(key string, plain []byte) ([]byte, error) {
	box, err := sealer(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, box.NonceSize())
	_, _ = rand.Read(nonce)
	return box.Seal(nonce, nonce, plain, []byte(about)), nil
}

func unseal(key string, sealed []byte) ([]byte, error) {
	box, err := sealer(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < box.NonceSize() {
		return nil, errors.New("the saved index is too short")
	}
	return box.Open(nil, sealed[:box.NonceSize()], sealed[box.NonceSize():], []byte(about))
}

func sealer(key string) (cipher.AEAD, error) {
	raw, err := hex.DecodeString(key)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// unsaved does not ask which is later: the clock of a Mac can go back.
func unsaved(tx *bolt.Tx) bool { return when(tx, "changed") != when(tx, "inSaved") }

func (a *account) unsaved() (is bool) {
	_ = a.db.View(func(tx *bolt.Tx) error { is = unsaved(tx); return nil })
	return is
}

// keepSaved saves the index once nothing has changed for a while, and at least every ten waits.
func (a *account) keepSaved() {
	wait := time.Duration(a.opt.SaveWait)
	for {
		<-a.poke
		for first := time.Now(); time.Since(first) < 10*wait; {
			select {
			case <-a.poke:
				continue
			case <-time.After(wait):
			}
			break
		}
		if !a.unsaved() {
			continue
		}
		if err := a.save(context.Background()); err != nil && !errors.Is(err, errSignedOut) {
			fs.Errorf(nil, "The index is not saved in Telegram: %v", err)
			time.AfterFunc(time.Minute, func() { _ = a.change(func(*bolt.Tx) error { return nil }) })
		}
	}
}

// save sends the index to the channel, then deletes the messages no file has any more.
func (a *account) save(ctx context.Context) error {
	a.saving.Lock()
	defer a.saving.Unlock()
	if !a.unsaved() {
		return nil
	}
	if _, _, err := a.ready(ctx); err != nil {
		return err
	}
	if _, err := a.target(ctx); err != nil { // the first channel has to be in the index
		return err
	}
	var packed bytes.Buffer
	var loose []message
	var changed int64 // the last change that is in this copy
	start := time.Now()
	err := a.db.View(func(tx *bolt.Tx) error {
		changed = when(tx, "changed")
		out := gzip.NewWriter(&packed)
		_, err := tx.WriteTo(out)
		_ = tx.Bucket(bLoose).ForEach(func(key, how []byte) error {
			if !bytes.Equal(how, sending) { // leaving: the last try did not reach Telegram
				loose = append(loose, messageOf(key))
			}
			return nil
		})
		return errors.Join(err, out.Close())
	})
	if err != nil {
		return err
	}
	sealed, err := seal(a.opt.IndexKey, packed.Bytes())
	if err != nil {
		return err
	}
	saved, err := a.sendNamed(ctx, bytes.NewReader(sealed), int64(len(sealed)), indexName+start.Format("2006-01-02-150405")+".bin")
	if err != nil {
		return err
	}
	if err := a.db.Update(func(tx *bolt.Tx) error {
		kept := append(indexes(tx), saved)
		old := kept[:max(0, len(kept)-keptIndexes)]
		kept = kept[len(old):]
		for _, p := range old {
			loose = append(loose, p.message)
		}
		return errors.Join(use(tx, []part{saved}, true), use(tx, old, false), putJSON(tx.Bucket(bMeta), []byte("indexes"), kept), setWhen(tx, "saved", start.UnixNano()), setWhen(tx, "inSaved", changed))
	}); err != nil {
		return err
	}
	return a.forget(ctx, loose)
}

func indexes(tx *bolt.Tx) (kept []part) {
	_ = json.Unmarshal(tx.Bucket(bMeta).Get([]byte("indexes")), &kept)
	return kept
}

// forget deletes messages from Telegram.
func (a *account) forget(ctx context.Context, all []message) error {
	byChannel := map[int64][]int{}
	for _, m := range all {
		byChannel[m.Channel] = append(byChannel[m.Channel], m.ID)
	}
	for id, list := range byChannel {
		peer, err := a.input(ctx, id)
		if err != nil {
			return err
		}
		client, _, err := a.ready(ctx)
		if err != nil {
			return err
		}
		for len(list) > 0 {
			var some []int
			next := list[:min(oneBatch, len(list))]
			list = list[len(next):]
			if err := a.db.Update(func(tx *bolt.Tx) (err error) {
				for _, one := range next {
					// Not when a file has taken it again since.
					if key := (message{id, one}).key(); tx.Bucket(bUses).Get(key) == nil && tx.Bucket(bLoose).Get(key) != nil {
						some = append(some, one)
						err = errors.Join(err, tx.Bucket(bLoose).Put(key, leaving))
					}
				}
				return err
			}); err != nil {
				return err
			}
			if len(some) == 0 {
				continue
			}
			if _, err := client.API().ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: peer.ChannelID, AccessHash: peer.AccessHash}, ID: some}); err != nil {
				return err
			}
			if err := a.db.Update(func(tx *bolt.Tx) (err error) {
				for _, one := range some {
					err = errors.Join(err, tx.Bucket(bLoose).Delete(message{id, one}.key()))
				}
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// recover finds the newest saved index in the channels of this account and puts it in place of the empty one.
func (a *account) recover(ctx context.Context) (string, error) {
	client, self, err := a.ready(ctx)
	if err != nil {
		return "", err
	}
	empty := false
	_ = a.db.View(func(tx *bolt.Tx) error {
		key, _ := tx.Bucket(bNodes).Cursor().First()
		empty = key == nil
		return nil
	})
	if !empty {
		return "", errors.New("there are files on the disk already")
	}
	channels, err := a.lookAround(ctx, client, self)
	if err != nil {
		return "", err
	}
	type copied struct {
		part
		name string
		own  bool
		date int
	}
	var all []copied
	var failed error
	for _, c := range channels {
		// By name, and the newest files in case the search does not find names.
		for _, query := range []string{"index", ""} {
			got, err := client.API().MessagesSearch(ctx, &tg.MessagesSearchRequest{Peer: c.AsInputPeer(), Q: query, Filter: &tg.InputMessagesFilterDocument{}, Limit: oneBatch})
			if err != nil && c.Creator { // the newest list may be there
				return "", err
			}
			if err != nil {
				failed = err
				continue
			}
			list, ok := got.AsModified()
			if !ok {
				continue
			}
			for _, one := range list.GetMessages() {
				doc := document(one)
				if doc == nil {
					continue
				}
				for _, attribute := range doc.Attributes {
					// .sql: from the time before this engine.
					if name, ok := attribute.(*tg.DocumentAttributeFilename); ok && strings.HasPrefix(name.FileName, indexName) && !strings.Contains(name.FileName, ".sql") {
						all = append(all, copied{part{message{c.ID, one.GetID()}, doc.Size}, name.FileName, c.Creator, one.(*tg.Message).Date})
					}
				}
			}
		}
	}
	// A channel of this account comes before one it was only let into, then the newest. The date is Telegram's, the one in the name is the Mac's.
	slices.SortFunc(all, func(x, y copied) int {
		if x.own != y.own {
			if x.own {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(y.date, x.date), cmp.Compare(y.ID, x.ID))
	})
	var best *copied
	var packed []byte
	for _, one := range slices.Compact(all) {
		sealed, err := io.ReadAll(a.read(ctx, []part{one.part}, 0, one.Size))
		if err != nil {
			return "", err
		}
		if packed, err = unseal(a.opt.IndexKey, sealed); err == nil { // otherwise it is of another disk
			best = &one
			break
		}
	}
	if best == nil && failed != nil {
		return "", failed
	}
	if best == nil {
		return "", errors.New("there is no saved index for this key in the channels of this account")
	}
	in, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return "", err
	}
	file := filepath.Join(a.opt.Dir, "found.db")
	out, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(file) }()
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return "", err
	}
	return best.name, a.fill(file, []part{best.part})
}

// fill copies every entry of another index into this one, which is empty.
func (a *account) fill(file string, kept []part) error {
	found, err := bolt.Open(file, 0o600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return err
	}
	defer func() { _ = found.Close() }()
	return a.db.Update(func(to *bolt.Tx) error {
		return found.View(func(from *bolt.Tx) error {
			for _, name := range buckets {
				source, target := from.Bucket(name), to.Bucket(name)
				if source == nil {
					return fmt.Errorf("the saved index has no %s", name)
				}
				if err := source.ForEach(target.Put); err != nil {
					return err
				}
				if err := target.SetSequence(source.Sequence()); err != nil {
					return err
				}
			}
			return errors.Join(use(to, kept, true), putJSON(to.Bucket(bMeta), []byte("indexes"), append(indexes(to), kept...)), touched(to))
		})
	})
}
