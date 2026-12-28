// Package telegram keeps files in a private Telegram channel, for rclone. Every part of a file is one message.
// It encrypts nothing: put rclone's crypt over it.
package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/hash"
	bolt "go.etcd.io/bbolt"
)

// Options of one account in rclone.conf.
type Options struct {
	Dir      string        `config:"dir"`
	APIID    int           `config:"api_id"`
	APIHash  string        `config:"api_hash"`
	PartSize fs.SizeSuffix `config:"part_size"`
	IndexKey string        `config:"index_key"`
	SaveWait fs.Duration   `config:"save_wait"`
	Fake     string        `config:"fake"`
}

func init() {
	fs.Register(&fs.RegInfo{Name: "telegram", Description: "A private Telegram channel", NewFs: NewFs, Overview: new(overview.BackendConfig), Options: []fs.Option{
		{Name: "dir", Required: true, Help: "Folder for the sign-in and the index of this account. Keep it on an encrypted volume."},
		{Name: "api_id", Required: true, Help: "From my.telegram.org/apps."},
		{Name: "api_hash", Required: true, Sensitive: true, Help: "From my.telegram.org/apps."},
		{Name: "part_size", Default: fs.SizeSuffix(1024 << 20), Help: "Files are cut into messages of this size: 2000 MiB at most, 4000 MiB with Telegram Premium."},
		{Name: "index_key", Required: true, Sensitive: true, Help: "64 hex characters. Encrypts the copy of the index kept in the channel."},
		{Name: "save_wait", Default: fs.Duration(30 * time.Second), Advanced: true, Help: "How long to wait after the last change before the index is saved to the channel."},
		{Name: "fake", Advanced: true, Hide: fs.OptionHideBoth, Help: "For tests: a file with the address and the key of a server that plays Telegram."},
	}})
}

// Fs is a folder in the storage of one account.
type Fs struct {
	name, root string
	opt        Options
	account    *account
	features   *fs.Features
}

// Object is a file.
type Object struct {
	fs     *Fs
	remote string
	node   *node
}

// NewFs opens an account. It works before the sign-in too: the index is on this Mac, only the bytes are in Telegram.
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	f := &Fs{name: name, root: clean(root)}
	if err := configstruct.Set(m, &f.opt); err != nil {
		return nil, err
	}
	var err error
	if f.account, err = open(f.opt); err != nil {
		return nil, err
	}
	f.features = (&fs.Features{CanHaveEmptyDirectories: true}).Fill(ctx, f)
	err = f.account.db.View(func(tx *bolt.Tx) error {
		_, _, err := file(tx, f.root)
		return err
	})
	if err == nil && f.root != "" {
		f.root = clean(path.Dir(f.root))
		return f, fs.ErrorIsFile
	}
	return f, nil
}

func clean(p string) string {
	if p = path.Clean("/" + p); p == "/" {
		return ""
	}
	return p[1:]
}

func (f *Fs) path(remote string) string { return clean(path.Join(f.root, remote)) }

// Name of the remote.
func (f *Fs) Name() string { return f.name }

// Root of the remote.
func (f *Fs) Root() string { return f.root }

// String describes the remote.
func (f *Fs) String() string { return "Telegram " + f.name + ":" + f.root }

// Precision of file times.
func (f *Fs) Precision() time.Duration { return time.Nanosecond }

// Hashes that are kept.
func (f *Fs) Hashes() hash.Set { return hash.NewHashSet(hash.SHA256) }

// Features of the remote.
func (f *Fs) Features() *fs.Features { return f.features }

// List a folder.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	err = f.account.db.View(func(tx *bolt.Tx) error {
		id, err := folder(tx, f.path(dir), false)
		if err != nil {
			return err
		}
		return children(tx, id, func(_ []byte, name string, n *node) error {
			remote := path.Join(dir, name)
			if n.Folder != 0 {
				entries = append(entries, fs.NewDir(remote, time.Unix(0, n.Time)))
			} else {
				entries = append(entries, &Object{f, remote, n})
			}
			return nil
		})
	})
	return entries, err
}

// NewObject finds a file.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	o := &Object{fs: f, remote: remote}
	if err := f.account.db.View(func(tx *bolt.Tx) (err error) {
		_, o.node, err = file(tx, f.path(remote))
		return err
	}); err != nil {
		return nil, err
	}
	return o, nil
}

// Put uploads a file.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o := &Object{fs: f, remote: src.Remote()}
	if err := o.Update(ctx, in, src, options...); err != nil {
		return nil, err
	}
	return o, nil
}

// Mkdir makes a folder.
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	return f.account.change(func(tx *bolt.Tx) error {
		if _, err := folder(tx, f.path(dir), false); err != fs.ErrorDirNotFound {
			return err
		}
		_, err := folder(tx, f.path(dir), true)
		return errors.Join(err, touched(tx))
	})
}

// removeDir removes a folder, with its files only if all is set.
func (f *Fs) removeDir(dir string, all bool) error {
	return f.account.change(func(tx *bolt.Tx) error {
		id, err := folder(tx, f.path(dir), false)
		if err != nil {
			return err
		}
		if all {
			err = clear(tx, id)
		} else {
			err = children(tx, id, func([]byte, string, *node) error { return fs.ErrorDirectoryNotEmpty })
		}
		if err != nil || id == 0 {
			return errors.Join(err, touched(tx))
		}
		key, _, err := place(tx, f.path(dir), false)
		if err != nil {
			return err
		}
		return errors.Join(tx.Bucket(bNodes).Delete(key), touched(tx))
	})
}

// Rmdir removes an empty folder.
func (f *Fs) Rmdir(ctx context.Context, dir string) error { return f.removeDir(dir, false) }

// Purge removes a folder with everything in it.
func (f *Fs) Purge(ctx context.Context, dir string) error { return f.removeDir(dir, true) }

// Copy makes a second file of the same messages: nothing is sent.
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	from, ok := src.(*Object)
	if !ok || from.fs.account != f.account {
		return nil, fs.ErrorCantCopy
	}
	var n *node
	if err := f.account.change(func(tx *bolt.Tx) (err error) {
		// As it is now: the parts it had before may be gone.
		if _, n, err = file(tx, from.fs.path(from.remote)); err != nil {
			return err
		}
		return put(tx, f.path(remote), n)
	}); err != nil {
		return nil, err
	}
	return &Object{f, remote, n}, nil
}

// Move renames a file.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	from, ok := src.(*Object)
	if !ok || from.fs.account != f.account {
		return nil, fs.ErrorCantMove
	}
	var n *node
	if err := f.account.change(func(tx *bolt.Tx) (err error) {
		old, to := from.fs.path(from.remote), f.path(remote)
		if _, n, err = file(tx, old); err != nil || old == to {
			return err
		}
		if err := put(tx, to, n); err != nil {
			return err
		}
		return remove(tx, old)
	}); err != nil {
		return nil, err
	}
	return &Object{f, remote, n}, nil
}

// DirMove moves a folder: one entry of the index.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	from, ok := src.(*Fs)
	if !ok || from.account != f.account {
		return fs.ErrorCantDirMove
	}
	old, to := from.path(srcRemote), f.path(dstRemote)
	if old == "" || to == old || len(to) > len(old) && to[:len(old)+1] == old+"/" {
		return fs.ErrorCantDirMove
	}
	return f.account.change(func(tx *bolt.Tx) error {
		if _, err := folder(tx, old, false); err != nil {
			return err
		}
		if _, err := folder(tx, to, false); err == nil {
			return fs.ErrorDirExists
		}
		newKey, there, err := place(tx, to, true)
		if err != nil {
			return err
		}
		if there != nil {
			return fs.ErrorIsFile
		}
		key, n, err := place(tx, old, false)
		if err != nil {
			return err
		}
		return errors.Join(putJSON(tx.Bucket(bNodes), newKey, n), tx.Bucket(bNodes).Delete(key), touched(tx))
	})
}

// Fs of the file.
func (o *Object) Fs() fs.Info { return o.fs }

// String is the path.
func (o *Object) String() string { return o.remote }

// Remote is the path.
func (o *Object) Remote() string { return o.remote }

// ModTime of the file.
func (o *Object) ModTime(context.Context) time.Time { return time.Unix(0, o.node.Time) }

// Size in bytes.
func (o *Object) Size() int64 { return o.node.Size }

// Storable is always true.
func (o *Object) Storable() bool { return true }

// Hash of the whole file.
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	if t != hash.SHA256 {
		return "", hash.ErrUnsupported
	}
	return o.node.Hash, nil
}

// SetModTime changes the time only.
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	return o.fs.account.change(func(tx *bolt.Tx) error {
		key, n, err := file(tx, o.fs.path(o.remote))
		if err != nil {
			return err
		}
		n.Time, o.node = t.UnixNano(), n
		return errors.Join(putJSON(tx.Bucket(bNodes), key, n), touched(tx))
	})
}

// Remove deletes the file. Its messages go after the next saved index.
func (o *Object) Remove(ctx context.Context) error {
	return o.fs.account.change(func(tx *bolt.Tx) error { return remove(tx, o.fs.path(o.remote)) })
}

// Open reads the file from Telegram.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	offset, limit := int64(0), int64(-1)
	for _, option := range options {
		switch x := option.(type) {
		case *fs.SeekOption:
			offset = x.Offset
		case *fs.RangeOption:
			offset, limit = x.Decode(o.node.Size)
		default:
			if option.Mandatory() {
				fs.Logf(o, "Unsupported mandatory option: %v", option)
			}
		}
	}
	end := o.node.Size
	if limit >= 0 && offset+limit < end {
		end = offset + limit
	}
	return o.fs.account.read(ctx, o.node.Parts, offset, end), nil
}

// Update uploads new content. The file changes in one step, once every part is in Telegram.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (err error) {
	size := src.Size()
	if size < 0 {
		return errors.New("the size of the file has to be known")
	}
	a, sum := o.fs.account, sha256.New()
	limit := min(a.part.Load(), a.limit())
	in = io.TeeReader(in, sum)
	n := &node{Size: size, Time: src.ModTime(ctx).UnixNano()}
	defer func() {
		if err != nil {
			a.letGo(n.Parts)
		}
	}()
	for left := size; left > 0; {
		length := min(left, limit)
		p, err := a.send(ctx, io.LimitReader(in, length), length)
		if err != nil {
			return fmt.Errorf("part %d: %w", len(n.Parts)+1, err)
		}
		n.Parts = append(n.Parts, p)
		left -= length
	}
	if extra, _ := io.CopyN(io.Discard, in, 1); extra > 0 {
		return fserrors.RetryErrorf("the file grew during the upload")
	}
	n.Hash = hex.EncodeToString(sum.Sum(nil))
	if err := a.change(func(tx *bolt.Tx) error { return put(tx, o.fs.path(src.Remote()), n) }); err != nil {
		return err
	}
	o.node = n
	return nil
}

var (
	_ fs.Fs       = (*Fs)(nil)
	_ fs.Purger   = (*Fs)(nil)
	_ fs.Copier   = (*Fs)(nil)
	_ fs.Mover    = (*Fs)(nil)
	_ fs.DirMover = (*Fs)(nil)
	_ fs.Object   = (*Object)(nil)
)
