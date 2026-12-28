package telegram

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	bolt "go.etcd.io/bbolt"
)

// The index says which messages make up which file. Buckets:
//
//	nodes     parent folder (8 bytes) + name -> node. A folder has an ID, so moving it changes one entry.
//	uses      message -> how many files have it as a part. A copy of a file shares its messages.
//	loose     message -> sending, gone or leaving. No file has it: the file is still being uploaded, or was deleted or replaced.
//	          What is gone leaves Telegram after the next saved index, never before: a saved index must not name
//	          messages that do not exist. Leaving: Telegram is being asked to delete it, no file can take it any more.
//	channels  channel -> chan
//	peers     account + channel -> access hash, which is different for every account
//	meta      changed, saved: times. indexes: the saved copies of this index, newest last
var buckets = [][]byte{bNodes, bUses, bLoose, bChannels, bPeers, bMeta}

var bNodes, bUses, bLoose, bChannels, bPeers, bMeta = []byte("nodes"), []byte("uses"), []byte("loose"), []byte("channels"), []byte("peers"), []byte("meta")

var sending, gone, leaving = []byte("s"), []byte("g"), []byte("l")

type message struct {
	Channel int64 `json:"c"`
	ID      int   `json:"m"`
}

type part struct {
	message
	Size int64 `json:"s"`
}

type node struct {
	Folder uint64 `json:"f,omitempty"` // the ID of a folder, 0 for a file
	Size   int64  `json:"s,omitempty"`
	Time   int64  `json:"t"` // nanoseconds
	Hash   string `json:"h,omitempty"`
	Parts  []part `json:"p,omitempty"`
}

type channel struct {
	Name     string `json:"name"`
	Selected bool   `json:"selected"`
}

func number(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func (m message) key() []byte { return append(number(uint64(m.Channel)), number(uint64(m.ID))...) }

func messageOf(key []byte) message {
	return message{int64(binary.BigEndian.Uint64(key)), int(binary.BigEndian.Uint64(key[8:]))}
}

func nodeKey(parent uint64, name string) []byte { return append(number(parent), name...) }

func getNode(tx *bolt.Tx, key []byte) (*node, error) {
	raw := tx.Bucket(bNodes).Get(key)
	if raw == nil {
		return nil, nil
	}
	n := new(node)
	return n, json.Unmarshal(raw, n)
}

func putJSON(b *bolt.Bucket, key []byte, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return b.Put(key, raw)
}

// folder returns the ID of a folder. The root always exists and is 0.
func folder(tx *bolt.Tx, dir string, create bool) (uint64, error) {
	var id uint64
	for _, name := range strings.FieldsFunc(dir, func(r rune) bool { return r == '/' }) {
		key := nodeKey(id, name)
		n, err := getNode(tx, key)
		switch {
		case err != nil:
			return 0, err
		case n == nil && !create:
			return 0, fs.ErrorDirNotFound
		case n == nil:
			next, err := tx.Bucket(bNodes).NextSequence()
			if err != nil {
				return 0, err
			}
			n = &node{Folder: next, Time: time.Now().UnixNano()}
			if err := putJSON(tx.Bucket(bNodes), key, n); err != nil {
				return 0, err
			}
		case n.Folder == 0:
			return 0, fs.ErrorIsFile
		}
		id = n.Folder
	}
	return id, nil
}

// place finds the entry of a path: its key and what is there now, nil if nothing.
func place(tx *bolt.Tx, p string, create bool) ([]byte, *node, error) {
	dir, name := path.Split(p)
	parent, err := folder(tx, dir, create)
	if err != nil {
		return nil, nil, err
	}
	key := nodeKey(parent, name)
	n, err := getNode(tx, key)
	return key, n, err
}

func file(tx *bolt.Tx, p string) ([]byte, *node, error) {
	key, n, err := place(tx, p, false)
	switch {
	case errors.Is(err, fs.ErrorDirNotFound), errors.Is(err, fs.ErrorIsFile), err == nil && n == nil:
		return nil, nil, fs.ErrorObjectNotFound
	case err == nil && n.Folder != 0:
		return nil, nil, fs.ErrorIsDir
	}
	return key, n, err
}

func children(tx *bolt.Tx, id uint64, each func(key []byte, name string, n *node) error) error {
	prefix, c := number(id), tx.Bucket(bNodes).Cursor()
	for key, raw := c.Seek(prefix); bytes.HasPrefix(key, prefix); key, raw = c.Next() {
		n := new(node)
		if err := json.Unmarshal(raw, n); err != nil {
			return err
		}
		if err := each(key, string(key[8:]), n); err != nil {
			return err
		}
	}
	return nil
}

// use counts one more file, or one less, for every part. What nobody uses becomes loose.
func use(tx *bolt.Tx, parts []part, more bool) error {
	uses, loose := tx.Bucket(bUses), tx.Bucket(bLoose)
	for _, p := range parts {
		key, count := p.key(), uint64(0)
		if raw := uses.Get(key); raw != nil {
			count = binary.BigEndian.Uint64(raw)
		}
		var err error
		switch {
		case more && bytes.Equal(loose.Get(key), leaving):
			err = errors.New("a part of this file was just deleted")
		case more:
			err = errors.Join(uses.Put(key, number(count+1)), loose.Delete(key))
		case count > 1:
			err = uses.Put(key, number(count-1))
		default:
			err = errors.Join(uses.Delete(key), loose.Put(key, gone))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// put writes a file and lets go of what was there before.
func put(tx *bolt.Tx, p string, n *node) error {
	key, old, err := place(tx, p, true)
	if err != nil {
		return err
	}
	if old != nil && old.Folder != 0 {
		return fs.ErrorIsDir
	}
	if err := use(tx, n.Parts, true); err != nil { // first, so that parts both have do not become loose
		return err
	}
	if old != nil {
		if err := use(tx, old.Parts, false); err != nil {
			return err
		}
	}
	return errors.Join(putJSON(tx.Bucket(bNodes), key, n), touched(tx))
}

func remove(tx *bolt.Tx, p string) error {
	key, n, err := file(tx, p)
	if err != nil {
		return err
	}
	return errors.Join(use(tx, n.Parts, false), tx.Bucket(bNodes).Delete(key), touched(tx))
}

// clear empties a folder, with everything in it.
func clear(tx *bolt.Tx, id uint64) error {
	type entry struct {
		key []byte
		*node
	}
	var inside []entry // first the list: the bucket must not change under the cursor
	err := children(tx, id, func(key []byte, _ string, n *node) error {
		inside = append(inside, entry{bytes.Clone(key), n})
		return nil
	})
	for _, e := range inside {
		if e.Folder != 0 {
			err = errors.Join(err, clear(tx, e.Folder))
		} else {
			err = errors.Join(err, use(tx, e.Parts, false))
		}
		err = errors.Join(err, tx.Bucket(bNodes).Delete(e.key))
	}
	return err
}

func when(tx *bolt.Tx, name string) int64 {
	if raw := tx.Bucket(bMeta).Get([]byte(name)); raw != nil {
		return int64(binary.BigEndian.Uint64(raw))
	}
	return 0
}

func setWhen(tx *bolt.Tx, name string, t int64) error {
	return tx.Bucket(bMeta).Put([]byte(name), number(uint64(t)))
}

func touched(tx *bolt.Tx) error { return setWhen(tx, "changed", time.Now().UnixNano()) }
