package telegram

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/downloader/fileref"
	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rclone/rclone/fs"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/time/rate"
)

const (
	mib      = 1 << 20
	about    = "tg-cloud" // the description of our channels: how they are found again on a new Mac
	oneBatch = 100        // messages in one request
)

var errSignedOut = errors.New("nobody is signed in to Telegram")

// account is one Telegram account: its connection and its index. Every Fs of the same folder shares it.
type account struct {
	opt Options
	db  *bolt.DB

	mu       sync.Mutex
	client   *telegram.Client
	online   chan struct{} // closed while up
	up       bool          // the connection to Telegram works now
	self     *tg.User      // nil when signed out
	restart  context.CancelFunc
	trouble  string
	loggedIn qrlogin.LoggedIn
	signing  *signing
	files    map[message]*tg.Document
	saving   sync.Mutex
	poke     chan struct{}
	dials    *rate.Limiter // new connections: many at once, then four a second
	making   sync.Mutex
	part     atomic.Int64 // the size of new parts
}

var (
	accounts   = map[string]*account{}
	accountsMu sync.Mutex
)

func open(opt Options) (*account, error) {
	accountsMu.Lock()
	defer accountsMu.Unlock()
	if a := accounts[opt.Dir]; a != nil {
		return a, nil
	}
	if key, err := hex.DecodeString(opt.IndexKey); err != nil || len(key) != 32 {
		return nil, errors.New("index_key has to be 64 hex characters")
	}
	if err := os.MkdirAll(opt.Dir, 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(opt.Dir, "index.db"), 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("the index is in use or broken: %w", err)
	}
	if err := db.Update(func(tx *bolt.Tx) (err error) {
		for _, name := range buckets {
			_, e := tx.CreateBucketIfNotExists(name)
			err = errors.Join(err, e)
		}
		if err != nil {
			return err
		}
		// Uploads that were running when the program ended are not running now.
		var left [][]byte
		_ = tx.Bucket(bLoose).ForEach(func(key, _ []byte) error { left = append(left, bytes.Clone(key)); return nil })
		for _, key := range left {
			err = errors.Join(err, tx.Bucket(bLoose).Put(key, gone))
		}
		return err
	}); err != nil {
		return nil, err
	}
	a := &account{opt: opt, db: db, online: make(chan struct{}), files: map[message]*tg.Document{}, poke: make(chan struct{}, 1), dials: rate.NewLimiter(4, 100)}
	a.part.Store(int64(opt.PartSize))
	accounts[opt.Dir] = a
	a.poke <- struct{}{} // what the last run did not save
	go a.connect()
	go a.keepSaved()
	return a, nil
}

// change runs one step that changes the index: all of it happens, or nothing.
func (a *account) change(step func(tx *bolt.Tx) error) error {
	err := a.db.Update(step)
	select {
	case a.poke <- struct{}{}:
	default:
	}
	return err
}

// --- the connection

func (a *account) options() (telegram.Options, error) {
	updates := tg.NewUpdateDispatcher()
	a.mu.Lock()
	a.loggedIn = qrlogin.OnLoginToken(updates)
	a.mu.Unlock()
	opt := telegram.Options{
		SessionStorage: &session.FileStorage{Path: filepath.Join(a.opt.Dir, "session.json")},
		UpdateHandler:  updates,
		Device:         telegram.DeviceConfig{DeviceModel: "Mac", SystemVersion: "macOS", AppVersion: "tg-cloud"},
		Middlewares:    []telegram.Middleware{telegram.MiddlewareFunc(patience)},
		OnSelfSuccess:  a.signedIn,
		// The library tries again at once when a connection fails. Without the network that would keep the processor busy.
		Resolver: dcs.Plain(dcs.PlainOptions{Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if err := a.dials.Wait(ctx); err != nil {
				return nil, err
			}
			return new(net.Dialer).DialContext(ctx, network, address)
		}}),
		OnConnectionState: func(now telegram.ConnectionState) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.line(now == telegram.ConnectionStateReady)
		},
		OnAuthLost: func(context.Context, error) error {
			a.signedIn(nil)
			return nil
		},
	}
	if a.opt.Fake == "" {
		return opt, nil
	}
	raw, err := os.ReadFile(a.opt.Fake)
	if err != nil {
		return opt, err
	}
	var fake struct {
		Port int
		Key  string
	}
	if err := json.Unmarshal(raw, &fake); err != nil {
		return opt, err
	}
	key, err := crypto.ParseRSAPublicKeys([]byte(fake.Key))
	if err != nil {
		return opt, err
	}
	opt.PublicKeys = []exchange.PublicKey{{RSA: key[0]}}
	opt.DCList = dcs.List{Options: []tg.DCOption{{ID: 2, IPAddress: "127.0.0.1", Port: fake.Port, Static: true}}}
	return opt, nil
}

// patience waits as long as Telegram asks to, up to ten minutes.
func patience(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		for {
			err := next.Invoke(ctx, input, output)
			wait, ok := tgerr.AsFloodWait(err)
			if !ok || wait > 10*time.Minute {
				return err
			}
			fs.Logf(nil, "Telegram asks to wait %v", wait)
			select {
			case <-time.After(wait + time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (a *account) connect() {
	for {
		ctx, cancel := context.WithCancel(context.Background())
		opt, err := a.options()
		if err == nil {
			client := telegram.NewClient(a.opt.APIID, a.opt.APIHash, opt)
			err = client.Run(ctx, func(ctx context.Context) error {
				status, err := client.Auth().Status(ctx)
				if err != nil {
					return err
				}
				a.signedIn(status.User)
				a.mu.Lock()
				a.client, a.restart, a.trouble = client, cancel, ""
				a.line(true)
				a.mu.Unlock()
				<-ctx.Done()
				return ctx.Err()
			})
		}
		a.mu.Lock()
		a.line(false)
		a.client = nil
		a.trouble = fmt.Sprint(err)
		a.mu.Unlock()
		if ctx.Err() != nil { // signed out on purpose
			continue
		}
		cancel()
		fs.Errorf(nil, "Telegram connection: %v", err)
		time.Sleep(5 * time.Second)
	}
}

// line notes whether the connection works. a.mu is held.
func (a *account) line(works bool) {
	switch {
	case works && !a.up && a.client != nil:
		a.up = true
		close(a.online)
	case !works && a.up:
		a.up = false
		a.online = make(chan struct{})
	}
}

func (a *account) signedIn(user *tg.User) {
	a.mu.Lock()
	a.self = user
	a.mu.Unlock()
}

// connected returns the client, waiting up to a minute for the connection.
func (a *account) connected(ctx context.Context) (*telegram.Client, error) {
	a.mu.Lock()
	online := a.online
	a.mu.Unlock()
	select {
	case <-online:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Minute):
		return nil, errors.New("no connection to Telegram")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client == nil {
		return nil, errors.New("no connection to Telegram")
	}
	return a.client, nil
}

// ready is connected and signed in.
func (a *account) ready(ctx context.Context) (*telegram.Client, *tg.User, error) {
	client, err := a.connected(ctx)
	if err != nil {
		return nil, nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.self == nil {
		return nil, nil, errSignedOut
	}
	return client, a.self, nil
}

// limit is the largest file Telegram takes from this account.
func (a *account) limit() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.self != nil && a.self.Premium {
		return 4000 * mib
	}
	return 2000 * mib
}

// --- channels

func (a *account) input(ctx context.Context, id int64) (*tg.InputPeerChannel, error) {
	client, self, err := a.ready(ctx)
	if err != nil {
		return nil, err
	}
	key := append(number(uint64(self.ID)), number(uint64(id))...)
	find := func() (peer *tg.InputPeerChannel) {
		_ = a.db.View(func(tx *bolt.Tx) error {
			if raw := tx.Bucket(bPeers).Get(key); raw != nil {
				peer = &tg.InputPeerChannel{ChannelID: id, AccessHash: int64(binary.BigEndian.Uint64(raw))}
			}
			return nil
		})
		return peer
	}
	if peer := find(); peer != nil {
		return peer, nil
	}
	if _, err := a.lookAround(ctx, client, self); err != nil {
		return nil, err
	}
	if peer := find(); peer != nil {
		return peer, nil
	}
	return nil, fmt.Errorf("this account is not in the channel %d", id)
}

// know keeps the access hash of a channel.
func (a *account) know(self *tg.User, c *tg.Channel) error {
	return a.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bPeers).Put(append(number(uint64(self.ID)), number(uint64(c.ID))...), number(uint64(c.AccessHash)))
	})
}

// lookAround goes through the chats of the account and returns the channels in it.
func (a *account) lookAround(ctx context.Context, client *telegram.Client, self *tg.User) (found []*tg.Channel, err error) {
	err = query.GetDialogs(client.API()).BatchSize(oneBatch).ForEach(ctx, func(_ context.Context, one dialogs.Elem) error {
		where, ok := one.Peer.(*tg.InputPeerChannel)
		if !ok {
			return nil
		}
		// Min: only what is needed to show its name, the access hash in it does not open the channel.
		c, ok := one.Entities.Channel(where.ChannelID)
		if !ok || c.Min {
			return nil
		}
		found = append(found, c)
		return a.know(self, c)
	})
	return found, err
}

// createChannel makes a private channel. New files go to it from now on.
func (a *account) createChannel(ctx context.Context, name string) (int64, error) {
	client, self, err := a.ready(ctx)
	if err != nil {
		return 0, err
	}
	got, err := client.API().ChannelsCreateChannel(ctx, &tg.ChannelsCreateChannelRequest{Broadcast: true, Title: name, About: about})
	if err != nil {
		return 0, err
	}
	list, ok := got.(interface{ GetChats() []tg.ChatClass })
	if !ok || len(list.GetChats()) == 0 {
		return 0, fmt.Errorf("unexpected answer %T", got)
	}
	c, ok := list.GetChats()[0].(*tg.Channel)
	if !ok {
		return 0, errors.New("Telegram did not make a channel")
	}
	return c.ID, errors.Join(a.know(self, c), a.choose(c.ID, name))
}

// choose makes a channel the one for new files, and adds it when it is new.
func (a *account) choose(id int64, name string) error {
	return a.change(func(tx *bolt.Tx) error {
		all := map[int64]channel{}
		if err := tx.Bucket(bChannels).ForEach(func(key, raw []byte) error {
			var c channel
			err := json.Unmarshal(raw, &c)
			all[int64(binary.BigEndian.Uint64(key))] = c
			return err
		}); err != nil {
			return err
		}
		if _, known := all[id]; !known {
			if name == "" {
				return errors.New("there is no such channel")
			}
			all[id] = channel{Name: name}
		}
		for one, c := range all {
			c.Selected = one == id
			if err := putJSON(tx.Bucket(bChannels), number(uint64(one)), c); err != nil {
				return err
			}
		}
		return touched(tx)
	})
}

// target is the channel for new files. The first one is made when it is needed.
func (a *account) target(ctx context.Context) (*tg.InputPeerChannel, error) {
	a.making.Lock()
	defer a.making.Unlock()
	var id int64
	if err := a.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bChannels).ForEach(func(key, raw []byte) error {
			var c channel
			err := json.Unmarshal(raw, &c)
			if c.Selected {
				id = int64(binary.BigEndian.Uint64(key))
			}
			return err
		})
	}); err != nil {
		return nil, err
	}
	if id == 0 {
		var err error
		if id, err = a.createChannel(ctx, "Telegram Disk"); err != nil {
			return nil, err
		}
	}
	return a.input(ctx, id)
}

// --- messages

// send uploads one part and returns it. Until a file has it, the part is loose.
func (a *account) send(ctx context.Context, in io.Reader, size int64) (part, error) {
	name := make([]byte, 12)
	_, _ = rand.Read(name)
	return a.sendNamed(ctx, in, size, hex.EncodeToString(name)+".bin")
}

func (a *account) sendNamed(ctx context.Context, in io.Reader, size int64, name string) (part, error) {
	client, _, err := a.ready(ctx)
	if err != nil {
		return part{}, err
	}
	peer, err := a.target(ctx)
	if err != nil {
		return part{}, err
	}
	count := &counter{in: in}
	uploaded, err := client.Uploader().Upload(ctx, uploader.NewUpload(name, count, size))
	if err != nil {
		return part{}, err
	}
	if count.n != size {
		return part{}, fmt.Errorf("the file became shorter: %d of %d bytes", count.n, size)
	}
	random, err := crypto.RandInt64(rand.Reader)
	if err != nil {
		return part{}, err
	}
	got, err := client.API().MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{Silent: true, Peer: peer, RandomID: random,
		Media: &tg.InputMediaUploadedDocument{ForceFile: true, File: uploaded, MimeType: "application/octet-stream",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}}})
	if err != nil {
		return part{}, err
	}
	updates, ok := got.(interface{ GetUpdates() []tg.UpdateClass })
	if !ok {
		return part{}, fmt.Errorf("unexpected answer %T", got)
	}
	// shortcut: a kill right here leaves one message in the channel that no index knows. It harms nothing but takes space;
	// note the name before sending and look for it after a restart if that starts to matter.
	for _, update := range updates.GetUpdates() {
		sent, ok := update.(*tg.UpdateNewChannelMessage)
		if !ok {
			continue
		}
		m := message{peer.ChannelID, sent.Message.GetID()}
		doc := document(sent.Message)
		if doc == nil || doc.Size != size {
			return part{}, errors.New("Telegram kept a different size")
		}
		if kept, ok := sent.Message.(*tg.Message); ok && kept.TTLPeriod != 0 {
			// It would delete itself after a while. The channel is told not to do that to the next ones, this one goes.
			_, err := client.API().MessagesSetHistoryTTL(ctx, &tg.MessagesSetHistoryTTLRequest{Peer: peer})
			a.letGo([]part{{m, size}})
			return part{}, errors.Join(errors.New("the channel had Auto-Delete on, the part has to be sent again"), err)
		}
		a.keep(m, doc)
		return part{m, size}, a.change(func(tx *bolt.Tx) error { return tx.Bucket(bLoose).Put(m.key(), sending) })
	}
	return part{}, errors.New("Telegram did not say where the part is")
}

type counter struct {
	in io.Reader
	n  int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.in.Read(p)
	c.n += int64(n)
	return n, err
}

// letGo marks parts of an upload that did not finish.
func (a *account) letGo(parts []part) {
	_ = a.change(func(tx *bolt.Tx) (err error) {
		for _, p := range parts {
			err = errors.Join(err, tx.Bucket(bLoose).Put(p.key(), gone))
		}
		return errors.Join(err, touched(tx))
	})
}

func document(m tg.MessageClass) *tg.Document {
	if m, ok := m.(*tg.Message); ok {
		if media, ok := m.Media.(*tg.MessageMediaDocument); ok {
			if doc, ok := media.Document.(*tg.Document); ok {
				return doc
			}
		}
	}
	return nil
}

func (a *account) keep(m message, doc *tg.Document) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.files) > 20000 {
		a.files = map[message]*tg.Document{}
	}
	a.files[m] = doc
}

// document finds the file of a message.
func (a *account) document(ctx context.Context, client *telegram.Client, m message) (*tg.Document, *tg.InputPeerChannel, error) {
	peer, err := a.input(ctx, m.Channel)
	if err != nil {
		return nil, nil, err
	}
	a.mu.Lock()
	doc := a.files[m]
	a.mu.Unlock()
	if doc != nil {
		return doc, peer, nil
	}
	got, err := client.API().ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: peer.ChannelID, AccessHash: peer.AccessHash}, ID: []tg.InputMessageClass{&tg.InputMessageID{ID: m.ID}}})
	if err != nil {
		return nil, nil, err
	}
	if list, ok := got.AsModified(); ok {
		for _, one := range list.GetMessages() {
			if doc = document(one); doc != nil && one.GetID() == m.ID {
				a.keep(m, doc)
				return doc, peer, nil
			}
		}
	}
	return nil, nil, fmt.Errorf("the message %d is gone from the channel", m.ID)
}

// window downloads bytes [from, to) of one part. from is a multiple of 1 MiB.
func (a *account) window(ctx context.Context, p part, from, to int64) ([]byte, error) {
	client, _, err := a.ready(ctx)
	if err != nil {
		return nil, err
	}
	doc, peer, err := a.document(ctx, client, p.message)
	if err != nil {
		return nil, err
	}
	if doc.Size != p.Size {
		return nil, fmt.Errorf("the message %d has %d bytes instead of %d", p.ID, doc.Size, p.Size)
	}
	where := doc.AsInputDocumentFileLocation("")
	out := &writer{from: from, data: make([]byte, to-from)}
	refresh := fileref.Message(client.API(), peer, p.ID, where)
	_, err = client.Download(where).WithRefresh(func(ctx context.Context) (tg.InputFileLocationClass, error) {
		a.mu.Lock()
		delete(a.files, p.message)
		a.mu.Unlock()
		return refresh(ctx)
	}).WithOffset(from).WithSize(to).WithThreads(8).Parallel(ctx, out)
	if err != nil {
		return nil, err
	}
	if out.n != to-from {
		return nil, fmt.Errorf("Telegram gave %d bytes instead of %d", out.n, to-from)
	}
	return out.data, nil
}

// writer takes the blocks of a window in any order. Telegram may send more than was asked, up to the end of a block.
type writer struct {
	from int64
	mu   sync.Mutex
	n    int64
	data []byte
}

func (w *writer) WriteAt(p []byte, at int64) (int, error) {
	if at -= w.from; at < 0 || at > int64(len(w.data)) {
		return len(p), nil
	}
	n := copy(w.data[at:], p)
	w.mu.Lock()
	w.n += int64(n)
	w.mu.Unlock()
	return len(p), nil
}

// reader gives a range of a file in order. One window is downloaded ahead.
type reader struct {
	cancel  context.CancelFunc
	windows chan []byte
	failed  error
	left    []byte
}

func (a *account) read(ctx context.Context, parts []part, from, end int64) io.ReadCloser {
	ctx, cancel := context.WithCancel(ctx)
	r := &reader{cancel: cancel, windows: make(chan []byte, 1)}
	go func() {
		defer close(r.windows)
		size := int64(mib)
		for _, p := range parts {
			// from and end count from the start of this part.
			for from < min(end, p.Size) {
				start := from / mib * mib
				stop := min(start+size, end, p.Size)
				data, err := a.window(ctx, p, start, stop)
				if err != nil {
					r.failed = err
					return
				}
				select {
				case r.windows <- data[from-start:]:
				case <-ctx.Done():
					r.failed = ctx.Err()
					return
				}
				from, size = stop, min(size*2, 8*mib)
			}
			from, end = max(0, from-p.Size), end-p.Size
			if end <= 0 {
				return
			}
		}
	}()
	return r
}

func (r *reader) Read(p []byte) (int, error) {
	for len(r.left) == 0 {
		data, ok := <-r.windows
		if !ok {
			if r.failed != nil {
				return 0, r.failed
			}
			return 0, io.EOF
		}
		r.left = data
	}
	n := copy(p, r.left)
	r.left = r.left[n:]
	return n, nil
}

func (r *reader) Close() error {
	r.cancel()
	return nil
}
