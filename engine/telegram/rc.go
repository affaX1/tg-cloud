package telegram

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"sort"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/rc"
	bolt "go.etcd.io/bbolt"
	"rsc.io/qr"
)

// What the disk's page asks for. Every call takes fs, the name of the account in rclone.conf, like "a:".
func init() {
	for name, call := range map[string]func(*account, context.Context, rc.Params) (rc.Params, error){
		"state":    (*account).rcState,
		"signin":   (*account).rcSignIn,
		"password": (*account).rcPassword,
		"signout":  (*account).rcSignOut,
		"channel":  (*account).rcChannel,
		"part":     (*account).rcPart,
		"save":     (*account).rcSave,
		"recover":  (*account).rcRecover,
		"import":   (*account).rcImport,
	} {
		rc.Add(rc.Call{Path: "telegram/" + name, Title: "Telegram account: " + name, Fn: func(ctx context.Context, in rc.Params) (rc.Params, error) {
			f, err := rc.GetFs(ctx, in)
			if err != nil {
				return nil, err
			}
			t, ok := f.(*Fs)
			if !ok {
				return nil, errors.New("this is not a Telegram account")
			}
			return call(t.account, ctx, in)
		}})
	}
	rc.Add(rc.Call{Path: "telegram/check", Title: "Read random pieces of random files", Fn: rcCheck})
}

func (a *account) rcState(ctx context.Context, in rc.Params) (rc.Params, error) {
	a.mu.Lock()
	out := rc.Params{"online": a.up, "signedIn": a.self != nil, "trouble": a.trouble}
	if a.self != nil {
		name := a.self.Username
		if name == "" {
			name = a.self.FirstName
		}
		out["name"], out["id"], out["premium"] = name, a.self.ID, a.self.Premium
	}
	a.mu.Unlock()
	out["limit"] = a.limit() / mib
	err := a.db.View(func(tx *bolt.Tx) error {
		type line struct {
			ID int64 `json:"id"`
			channel
			Parts int   `json:"parts"`
			Bytes int64 `json:"bytes"`
		}
		lines := map[int64]*line{}
		if err := tx.Bucket(bChannels).ForEach(func(key, raw []byte) error {
			id := messageOf(append(bytes.Clone(key), make([]byte, 8)...)).Channel
			lines[id] = &line{ID: id}
			return json.Unmarshal(raw, &lines[id].channel)
		}); err != nil {
			return err
		}
		seen, files := map[message]bool{}, 0
		if err := tx.Bucket(bNodes).ForEach(func(_, raw []byte) error {
			var n node
			if err := json.Unmarshal(raw, &n); err != nil {
				return err
			}
			if n.Folder == 0 {
				files++
			}
			for _, p := range n.Parts {
				if to := lines[p.Channel]; to != nil && !seen[p.message] {
					seen[p.message] = true
					to.Parts++
					to.Bytes += p.Size
				}
			}
			return nil
		}); err != nil {
			return err
		}
		list := []*line{}
		for _, one := range lines {
			list = append(list, one)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		out["channels"], out["files"], out["loose"] = list, files, tx.Bucket(bLoose).Stats().KeyN
		out["changed"], out["saved"] = when(tx, "changed")/int64(time.Second), when(tx, "saved")/int64(time.Second)
		out["unsaved"] = unsaved(tx)
		return nil
	})
	return out, err
}

// --- signing in

type signing struct {
	URL      string
	Password chan string // not nil while the cloud password is needed
	Hint     string
	Trouble  string
	Done     bool
}

// rcSignIn starts the sign-in, or tells how it is going: an address to show as a QR code, or that a password is needed.
func (a *account) rcSignIn(ctx context.Context, in rc.Params) (rc.Params, error) {
	client, err := a.connected(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.self != nil {
		a.signing = nil
		return rc.Params{"signedIn": true}, nil
	}
	if a.signing == nil || a.signing.Done {
		s := &signing{}
		if a.signing != nil {
			s.Trouble = a.signing.Trouble
		}
		a.signing = s
		go func() {
			err := a.signIn(s, client)
			if err == nil {
				var self *tg.User
				if self, err = client.Self(context.Background()); err == nil {
					a.signedIn(self)
				}
			}
			a.mu.Lock()
			s.Done, s.URL, s.Password = true, "", nil
			if err != nil {
				s.Trouble = explain(err)
			}
			a.mu.Unlock()
		}()
	}
	out := rc.Params{"signedIn": false, "password": a.signing.Password != nil, "hint": a.signing.Hint, "trouble": a.signing.Trouble}
	if a.signing.URL != "" {
		code, err := qr.Encode(a.signing.URL, qr.M)
		if err != nil {
			return nil, err
		}
		code.Scale = 8
		out["qr"] = base64.StdEncoding.EncodeToString(code.PNG())
		if a.opt.Fake != "" {
			out["url"] = a.signing.URL
		}
	}
	return out, nil
}

func (a *account) signIn(s *signing, client *telegram.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	a.mu.Lock()
	loggedIn := a.loggedIn
	a.mu.Unlock()
	_, err := client.QR().Auth(ctx, loggedIn, func(_ context.Context, token qrlogin.Token) error {
		a.mu.Lock()
		s.URL = token.URL()
		a.mu.Unlock()
		return nil
	})
	if !tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
		return err
	}
	if about, err := client.API().AccountGetPassword(ctx); err == nil {
		a.mu.Lock()
		s.Hint = about.Hint
		a.mu.Unlock()
	}
	for {
		answer := make(chan string)
		a.mu.Lock()
		s.URL, s.Password = "", answer
		a.mu.Unlock()
		select {
		case given := <-answer:
			_, err := client.Auth().Password(ctx, given)
			if !errors.Is(err, auth.ErrPasswordInvalid) {
				return err
			}
			a.mu.Lock()
			s.Trouble = explain(err)
			a.mu.Unlock()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func explain(err error) string {
	switch {
	case errors.Is(err, auth.ErrPasswordInvalid):
		return "Wrong password."
	case errors.Is(err, context.DeadlineExceeded):
		return "The code was not used for 15 minutes."
	}
	return err.Error()
}

func (a *account) rcPassword(ctx context.Context, in rc.Params) (rc.Params, error) {
	given, err := in.GetString("password")
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	var to chan string
	if a.signing != nil {
		to, a.signing.Password, a.signing.Trouble = a.signing.Password, nil, ""
	}
	a.mu.Unlock()
	if to == nil {
		return nil, errors.New("no password is needed now")
	}
	select {
	case to <- given:
		return nil, nil
	case <-time.After(10 * time.Second):
		return nil, errors.New("the sign-in has ended, start again")
	}
}

func (a *account) rcSignOut(ctx context.Context, in rc.Params) (rc.Params, error) {
	client, _, err := a.ready(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := client.LogOut(ctx); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.self, a.signing = nil, nil
	a.restart() // a new connection with a new key: the library would not save the old one again
	return nil, nil
}

// --- the rest

// rcChannel makes a new channel (name) or chooses one of ours (id) for new files.
func (a *account) rcChannel(ctx context.Context, in rc.Params) (rc.Params, error) {
	if id, err := in.GetInt64("id"); err == nil {
		return nil, a.choose(id, "")
	}
	name, err := in.GetString("name")
	if err != nil {
		return nil, err
	}
	id, err := a.createChannel(ctx, name)
	return rc.Params{"id": id}, err
}

// rcPart sets the size of new parts, in MiB.
func (a *account) rcPart(ctx context.Context, in rc.Params) (rc.Params, error) {
	size, err := in.GetInt64("size")
	if err != nil {
		return nil, err
	}
	if size < 1 || size > 4000 {
		return nil, errors.New("a part has 1 to 4000 MiB")
	}
	a.part.Store(size * mib)
	return nil, nil
}

func (a *account) rcSave(ctx context.Context, in rc.Params) (rc.Params, error) {
	return nil, a.save(ctx)
}

func (a *account) rcRecover(ctx context.Context, in rc.Params) (rc.Params, error) {
	name, err := a.recover(ctx)
	return rc.Params{"index": name}, err
}

// rcImport takes files that are in Telegram already, uploaded by another program, from a JSON file:
// {"channels": [{"id", "name", "selected"}], "files": [{"path", "size", "time", "folder", "parts": [{"c", "m", "s"}]}]}.
func (a *account) rcImport(ctx context.Context, in rc.Params) (rc.Params, error) {
	name, err := in.GetString("file")
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var list struct {
		Channels []struct {
			ID int64
			channel
		}
		Files []struct {
			Path       string
			Size, Time int64
			Folder     bool
			Parts      []part
		}
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	err = a.change(func(tx *bolt.Tx) error {
		if key, _ := tx.Bucket(bNodes).Cursor().First(); key != nil {
			return errors.New("there are files on the disk already")
		}
		for _, c := range list.Channels {
			if err := putJSON(tx.Bucket(bChannels), number(uint64(c.ID)), c.channel); err != nil {
				return err
			}
		}
		for _, f := range list.Files {
			if f.Folder {
				if _, err := folder(tx, f.Path, true); err != nil {
					return fmt.Errorf("%s: %w", f.Path, err)
				}
				continue
			}
			sum := int64(0)
			for _, p := range f.Parts {
				sum += p.Size
			}
			if sum != f.Size {
				return fmt.Errorf("%s: its parts have %d bytes of %d", f.Path, sum, f.Size)
			}
			if err := put(tx, clean(f.Path), &node{Size: f.Size, Time: f.Time, Parts: f.Parts}); err != nil {
				return fmt.Errorf("%s: %w", f.Path, err)
			}
		}
		return touched(tx)
	})
	return rc.Params{"files": len(list.Files)}, err
}

// rcCheck reads up to `files` random files through fs, a random piece of each. With crypt in fs, a changed byte is noticed.
func rcCheck(ctx context.Context, in rc.Params) (rc.Params, error) {
	f, err := rc.GetFs(ctx, in)
	if err != nil {
		return nil, err
	}
	// Ask the channel for every message again: a file that was opened lately can still be read after its message is gone.
	accountsMu.Lock()
	for _, a := range accounts {
		a.mu.Lock()
		a.files = map[message]*tg.Document{}
		a.mu.Unlock()
	}
	accountsMu.Unlock()
	want, err := in.GetInt64("files")
	if err != nil {
		want = 5
	}
	var all []fs.Object
	if err := operations.ListFn(ctx, f, func(o fs.Object) { all = append(all, o) }); err != nil {
		return nil, err
	}
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	all, bad, count := all[:min(int(want), len(all))], []string{}, len(all)
	for _, o := range all {
		from := rand.Int64N(max(1, o.Size()-mib))
		in, err := o.Open(ctx, &fs.RangeOption{Start: from, End: min(o.Size(), from+mib) - 1})
		if err == nil {
			_, err = io.Copy(io.Discard, in)
			err = errors.Join(err, in.Close())
		}
		if err != nil && o.Size() > 0 {
			bad = append(bad, path.Base(o.Remote()))
			fs.Errorf(o, "check: %v", err)
		}
	}
	return rc.Params{"files": count, "read": len(all), "bad": bad}, nil
}
