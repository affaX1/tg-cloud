// A server that plays Telegram for test.py: two people, private channels, files on this disk. It talks the real protocol.
//
//	faketelegram FOLDER   writes FOLDER/fake.json (address and key) once it is ready
//
// It is driven over http://127.0.0.1:PORT+1 : /scan?url=&user=  /state  /do?forget=ID  /do?premium=1  /do?slow=MS  /do?expire  /do?flood=N  /do?drop
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/crypto/srp"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/transport"
)

type person struct {
	ID       int64
	Name     string
	Password string
	Premium  bool
}

type post struct {
	ID    int
	Name  string
	Size  int64
	File  string
	Doc   int64
	Date  int
	TTL   int
	Owner int64
}

type channel struct {
	ID      int64
	Title   string
	Members []int64
	Posts   []*post
	Next    int
	TTL     int
}

type fake struct {
	mu       sync.Mutex
	folder   string
	deaf     bool
	away     bool
	people   []*person
	channels []*channel
	signed   map[[8]byte]*person       // by the key of the connection
	waiting  map[string]tgtest.Session // shown QR codes
	scanned  map[[8]byte]*person       // the code was scanned, the sign-in is not finished
	guess    map[[8]byte][2]*big.Int   // SRP: b and B
	names    map[int64]string          // names of uploaded files
	made     int64
	slow     atomic.Int64
	epoch    byte // file references of another epoch are expired
	flood    int
	sent     int64
	server   *tgtest.Server
	conns    []net.Conn
}

var salts = [2][]byte{bytes.Repeat([]byte{1}, 40), bytes.Repeat([]byte{2}, 16)}

func (f *fake) user(p *person) *tg.User {
	return &tg.User{Self: true, ID: p.ID, FirstName: p.Name, Username: p.Name, Premium: p.Premium, AccessHash: p.ID}
}

func (f *fake) see(p *person, c *channel) *tg.Channel {
	return &tg.Channel{ID: c.ID, Title: c.Title, Broadcast: true, Creator: c.Members[0] == p.ID, AccessHash: c.ID*31 + p.ID, Photo: &tg.ChatPhotoEmpty{}, Date: 1}
}

// find checks what the real one checks: the access hash belongs to one person.
func (f *fake) find(p *person, id, hash int64) (*channel, error) {
	for _, c := range f.channels {
		if c.ID == id && slices.Contains(c.Members, p.ID) && hash == c.ID*31+p.ID {
			return c, nil
		}
	}
	return nil, tgerr.New(400, "CHANNEL_INVALID")
}

func (f *fake) message(c *channel, m *post) *tg.Message {
	return &tg.Message{ID: m.ID, PeerID: &tg.PeerChannel{ChannelID: c.ID}, Date: m.Date, TTLPeriod: m.TTL, Post: true, Media: &tg.MessageMediaDocument{Document: &tg.Document{
		ID: m.Doc, AccessHash: m.Doc * 7, FileReference: []byte{f.epoch}, Date: m.Date, MimeType: "application/octet-stream", Size: m.Size, DCID: 2,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: m.Name}}}}}
}

func (f *fake) list(p *person, c *channel, keep func(*post) bool) *tg.MessagesChannelMessages {
	out := &tg.MessagesChannelMessages{Chats: []tg.ChatClass{f.see(p, c)}}
	for _, m := range c.Posts {
		if keep(m) {
			out.Messages = append(out.Messages, f.message(c, m))
		}
	}
	out.Count = len(out.Messages)
	return out
}

func decode[T bin.Decoder](to T, b *bin.Buffer) T {
	if err := to.Decode(b); err != nil {
		panic(err)
	}
	return to
}

func (f *fake) answer(req *tgtest.Request) (bin.Encoder, error) {
	id, err := req.Buf.PeekID()
	if err != nil {
		return nil, err
	}
	key := req.Session.AuthKey.ID
	if id == tg.UploadSaveBigFilePartRequestTypeID {
		time.Sleep(time.Duration(f.slow.Load()))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	me := f.signed[key]
	switch id { // what works before the sign-in
	case tg.HelpGetConfigRequestTypeID:
		return &tg.Config{ThisDC: 2, DCOptions: []tg.DCOption{{ID: 2, IPAddress: "127.0.0.1", Port: port, Static: true}}}, nil
	case tg.AuthExportLoginTokenRequestTypeID:
		if p := f.scanned[key]; p != nil {
			if p.Password != "" {
				return nil, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
			}
			f.signed[key] = p
			return &tg.AuthLoginTokenSuccess{Authorization: &tg.AuthAuthorization{User: f.user(p)}}, nil
		}
		token := make([]byte, 16)
		_, _ = rand.Read(token)
		f.waiting[base64.RawURLEncoding.EncodeToString(token)] = req.Session
		return &tg.AuthLoginToken{Expires: int(time.Now().Add(30 * time.Second).Unix()), Token: token}, nil
	case tg.AccountGetPasswordRequestTypeID:
		p := f.scanned[key]
		if p == nil {
			return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		return f.askPassword(key, p)
	case tg.AuthCheckPasswordRequestTypeID:
		p, given := f.scanned[key], decode(&tg.AuthCheckPasswordRequest{}, req.Buf).Password.(*tg.InputCheckPasswordSRP)
		if p == nil || !f.checkPassword(key, p, given) {
			return nil, tgerr.New(400, "PASSWORD_HASH_INVALID")
		}
		f.signed[key] = p
		return &tg.AuthAuthorization{User: f.user(p)}, nil
	}
	if me == nil {
		return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	switch id {
	case tg.UsersGetUsersRequestTypeID:
		return &tg.UserClassVector{Elems: []tg.UserClass{f.user(me)}}, nil
	case tg.AuthLogOutRequestTypeID:
		delete(f.signed, key)
		delete(f.scanned, key)
		return &tg.AuthLoggedOut{}, nil
	case tg.ChannelsCreateChannelRequestTypeID:
		r := decode(&tg.ChannelsCreateChannelRequest{}, req.Buf)
		f.made++
		c := &channel{ID: 1000 + f.made, Title: r.Title, Members: []int64{me.ID}, Next: 2}
		for _, p := range f.people { // so that the spare account can be tried without an invitation
			if p != me {
				c.Members = append(c.Members, p.ID)
			}
		}
		f.channels = append(f.channels, c)
		return &tg.Updates{Chats: []tg.ChatClass{f.see(me, c)}}, nil
	case tg.MessagesGetDialogsRequestTypeID:
		out := &tg.MessagesDialogs{Dialogs: []tg.DialogClass{}, Chats: []tg.ChatClass{}, Messages: []tg.MessageClass{}}
		for _, c := range f.channels {
			if slices.Contains(c.Members, me.ID) {
				out.Chats = append(out.Chats, f.see(me, c))
				out.Dialogs = append(out.Dialogs, &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: c.ID}})
			}
		}
		return out, nil
	case tg.ChannelsGetMessagesRequestTypeID:
		r := decode(&tg.ChannelsGetMessagesRequest{}, req.Buf)
		c, err := f.find(me, r.Channel.(*tg.InputChannel).ChannelID, r.Channel.(*tg.InputChannel).AccessHash)
		if err != nil {
			return nil, err
		}
		return f.list(me, c, func(m *post) bool {
			return slices.ContainsFunc(r.ID, func(one tg.InputMessageClass) bool { return one.(*tg.InputMessageID).ID == m.ID })
		}), nil
	case tg.MessagesSetHistoryTTLRequestTypeID:
		r := decode(&tg.MessagesSetHistoryTTLRequest{}, req.Buf)
		c, err := f.find(me, r.Peer.(*tg.InputPeerChannel).ChannelID, r.Peer.(*tg.InputPeerChannel).AccessHash)
		if err != nil {
			return nil, err
		}
		c.TTL = r.Period
		return &tg.Updates{}, nil
	case tg.MessagesSearchRequestTypeID:
		if f.deaf {
			return nil, tgerr.New(400, "SEARCH_QUERY_EMPTY")
		}
		r := decode(&tg.MessagesSearchRequest{}, req.Buf)
		c, err := f.find(me, r.Peer.(*tg.InputPeerChannel).ChannelID, r.Peer.(*tg.InputPeerChannel).AccessHash)
		if err != nil {
			return nil, err
		}
		return f.list(me, c, func(m *post) bool { return strings.HasPrefix(m.Name, r.Q) }), nil
	case tg.ChannelsDeleteMessagesRequestTypeID:
		r := decode(&tg.ChannelsDeleteMessagesRequest{}, req.Buf)
		c, err := f.find(me, r.Channel.(*tg.InputChannel).ChannelID, r.Channel.(*tg.InputChannel).AccessHash)
		if err != nil {
			return nil, err
		}
		c.Posts = slices.DeleteFunc(c.Posts, func(m *post) bool {
			gone := slices.Contains(r.ID, m.ID)
			if gone {
				_ = os.Remove(m.File)
			}
			return gone
		})
		return &tg.MessagesAffectedMessages{}, nil
	case tg.MessagesSendMediaRequestTypeID:
		return f.post(me, decode(&tg.MessagesSendMediaRequest{}, req.Buf))
	case tg.UploadSaveFilePartRequestTypeID:
		r := decode(&tg.UploadSaveFilePartRequest{}, req.Buf)
		return f.save(r.FileID, r.FilePart, r.Bytes, 0)
	case tg.UploadSaveBigFilePartRequestTypeID:
		r := decode(&tg.UploadSaveBigFilePartRequest{}, req.Buf)
		return f.save(r.FileID, r.FilePart, r.Bytes, r.FileTotalParts)
	case tg.UploadGetFileRequestTypeID:
		return f.read(decode(&tg.UploadGetFileRequest{}, req.Buf))
	}
	return nil, tgerr.New(400, fmt.Sprintf("NOT_PLAYED_%x", id))
}

func (f *fake) upload(id int64) string {
	return filepath.Join(f.folder, "up-"+strconv.FormatInt(id, 16))
}

const block = 512 << 10

func (f *fake) save(id int64, n int, data []byte, total int) (bin.Encoder, error) {
	if f.flood > 0 {
		f.flood--
		return nil, tgerr.New(420, "FLOOD_WAIT_1")
	}
	if len(data) > block || total > 8000 {
		return nil, tgerr.New(400, "FILE_PARTS_INVALID")
	}
	if err := os.MkdirAll(f.upload(id)+".parts", 0o700); err != nil {
		return nil, err
	}
	return &tg.BoolTrue{}, os.WriteFile(filepath.Join(f.upload(id)+".parts", strconv.Itoa(n)), data, 0o600)
}

// join makes one file of the blocks, which came in any order.
func (f *fake) join(id int64, parts int) error {
	out, err := os.Create(f.upload(id))
	if err != nil {
		return err
	}
	for n := range parts {
		data, err := os.ReadFile(filepath.Join(f.upload(id)+".parts", strconv.Itoa(n)))
		if err != nil {
			return tgerr.New(400, fmt.Sprintf("FILE_PART_%d_MISSING", n))
		}
		if _, err := out.Write(data); err != nil {
			return err
		}
	}
	return errors.Join(out.Close(), os.RemoveAll(f.upload(id)+".parts"))
}

func (f *fake) post(me *person, r *tg.MessagesSendMediaRequest) (bin.Encoder, error) {
	c, err := f.find(me, r.Peer.(*tg.InputPeerChannel).ChannelID, r.Peer.(*tg.InputPeerChannel).AccessHash)
	if err != nil {
		return nil, err
	}
	media := r.Media.(*tg.InputMediaUploadedDocument)
	file := media.File.(interface {
		GetID() int64
		GetParts() int
		GetName() string
	})
	if err := f.join(file.GetID(), file.GetParts()); err != nil {
		return nil, err
	}
	info, err := os.Stat(f.upload(file.GetID()))
	if err != nil {
		return nil, tgerr.New(400, "FILE_PARTS_INVALID")
	}
	limit := int64(4000)
	if me.Premium {
		limit = 8000
	}
	if info.Size() > limit*block {
		return nil, tgerr.New(400, "FILE_PARTS_INVALID")
	}
	f.sent += info.Size()
	m := &post{ID: c.Next, Name: file.GetName(), Size: info.Size(), File: f.upload(file.GetID()), Doc: file.GetID(), Date: int(time.Now().Unix()), TTL: c.TTL, Owner: me.ID}
	c.Next++
	c.Posts = append(c.Posts, m)
	return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: m.ID, RandomID: r.RandomID},
		&tg.UpdateNewChannelMessage{Message: f.message(c, m), Pts: 1, PtsCount: 1}}, Chats: []tg.ChatClass{f.see(me, c)}}, nil
}

func (f *fake) read(r *tg.UploadGetFileRequest) (bin.Encoder, error) {
	if f.flood > 0 {
		f.flood--
		return nil, tgerr.New(420, "FLOOD_WAIT_1")
	}
	at := r.Location.(*tg.InputDocumentFileLocation)
	if at.AccessHash != at.ID*7 {
		return nil, tgerr.New(400, "LOCATION_INVALID")
	}
	if !bytes.Equal(at.FileReference, []byte{f.epoch}) {
		return nil, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	}
	// The rules of upload.getFile: whole KiB when precise, never over a border of 1 MiB.
	if r.Limit <= 0 || r.Limit > 1<<20 || r.Offset%1024 != 0 || r.Limit%1024 != 0 || r.Offset>>20 != (r.Offset+int64(r.Limit)-1)>>20 {
		return nil, tgerr.New(400, "LIMIT_INVALID")
	}
	file, err := os.Open(f.upload(at.ID))
	if err != nil {
		return nil, tgerr.New(400, "FILE_ID_INVALID")
	}
	defer func() { _ = file.Close() }()
	data := make([]byte, r.Limit)
	n, err := file.ReadAt(data, r.Offset)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return &tg.UploadFile{Type: &tg.StorageFilePartial{}, Bytes: data[:n]}, nil
}

// --- the cloud password: the server's half of SRP, https://core.telegram.org/api/srp

func hash(all ...[]byte) []byte {
	sum := sha256.Sum256(bytes.Join(all, nil))
	return sum[:]
}

func pad(n *big.Int) []byte { return n.FillBytes(make([]byte, 256)) }

func algo() tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow {
	return tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{Salt1: salts[0], Salt2: salts[1], G: 3, P: prime.Bytes()}
}

func (f *fake) verifier(p *person) *big.Int {
	in := algo()
	// NewHash adds random bytes to salt 1, and Telegram keeps the longer one. Do as Telegram does.
	made, salt, err := srp.NewSRP(zeros{}).NewHash([]byte(p.Password), srp.Input(in))
	if err != nil {
		panic(err)
	}
	salts1 = salt
	return new(big.Int).SetBytes(made)
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

var salts1 []byte

func (f *fake) askPassword(key [8]byte, p *person) (bin.Encoder, error) {
	v, b := f.verifier(p), new(big.Int).SetBytes(hash([]byte("b"), key[:]))
	k := new(big.Int).SetBytes(hash(prime.Bytes(), pad(big.NewInt(3))))
	B := new(big.Int).Mul(k, v)
	B.Add(B, new(big.Int).Exp(big.NewInt(3), b, prime)).Mod(B, prime)
	f.guess[key] = [2]*big.Int{b, B}
	current := algo()
	current.Salt1 = salts1
	next := algo()
	out := &tg.AccountPassword{HasPassword: true, CurrentAlgo: &current, SRPB: pad(B), SRPID: 1, Hint: "the usual", NewAlgo: &next,
		NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{}, SecureRandom: make([]byte, 256)}
	_, _ = rand.Read(out.SecureRandom)
	out.SetFlags()
	return out, nil
}

func (f *fake) checkPassword(key [8]byte, p *person, given *tg.InputCheckPasswordSRP) bool {
	v, b, B, A := f.verifier(p), f.guess[key][0], f.guess[key][1], new(big.Int).SetBytes(given.A)
	if b == nil {
		return false
	}
	u := new(big.Int).SetBytes(hash(pad(A), pad(B)))
	s := new(big.Int).Exp(v, u, prime)
	s.Mul(s, A).Exp(s, b, prime)
	mixed := hash(prime.Bytes())
	for i, one := range hash(pad(big.NewInt(3))) {
		mixed[i] ^= one
	}
	return bytes.Equal(given.M1, hash(mixed, hash(salts1), hash(salts[1]), pad(A), pad(B), hash(pad(s))))
}

// The prime every Telegram client knows.
const primeHex = "C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
	"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F642477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
	"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
	"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"

// --- driving it

func (f *fake) control(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	switch r.URL.Path {
	case "/scan":
		_, token, _ := strings.Cut(q.Get("url"), "token=")
		session, ok := f.waiting[strings.TrimRight(token, "=")]
		if !ok {
			http.Error(w, "no such code", 404)
			return
		}
		for _, p := range f.people {
			if p.Name == q.Get("user") {
				f.scanned[session.AuthKey.ID] = p
			}
		}
		if err := f.server.SendUpdates(context.Background(), session, &tg.UpdateLoginToken{}); err != nil {
			http.Error(w, err.Error(), 500)
		}
	case "/state":
		_ = json.NewEncoder(w).Encode(map[string]any{"channels": f.channels, "sent": f.sent, "signed": len(f.signed)})
	case "/do":
		if q.Has("expire") {
			f.epoch++
		}
		if q.Has("flood") {
			f.flood, _ = strconv.Atoi(q.Get("flood"))
		}
		if q.Has("slow") { // milliseconds for every half MiB that comes
			f.slow.Store(number(q.Get("slow")) * int64(time.Millisecond))
		}
		if q.Has("forget") { // the channels of one person are gone, with everything in them
			f.channels = slices.DeleteFunc(f.channels, func(c *channel) bool { return c.Members[0] == number(q.Get("forget")) })
		}
		if q.Has("ttl") {
			for _, c := range f.channels {
				c.TTL = int(number(q.Get("ttl")))
			}
		}
		if q.Has("deaf") { // searching does not work
			f.deaf = q.Get("deaf") == "1"
		}
		if q.Has("premium") {
			f.people[0].Premium = q.Get("premium") == "1"
		}
		if q.Has("hide") { // the message is deleted, its file can still be read by those who know where it is
			for _, c := range f.channels {
				c.Posts = slices.DeleteFunc(c.Posts, func(m *post) bool { return c.ID == number(q.Get("channel")) && m.ID == int(number(q.Get("hide"))) })
			}
		}
		if q.Has("break") { // one byte of a message is not what was sent
			for _, c := range f.channels {
				for _, m := range c.Posts {
					if c.ID == number(q.Get("channel")) && m.ID == int(number(q.Get("break"))) {
						file, _ := os.OpenFile(m.File, os.O_RDWR, 0)
						one := make([]byte, 1) // in every 64 KiB with all, so that any piece shows it. A second time puts it back
						for at := m.Size / 2 % 65536; at < m.Size; at += 65536 {
							if q.Has("all") || at == m.Size/2 {
								_, _ = file.ReadAt(one, at)
								one[0] ^= 1
								_, _ = file.WriteAt(one, at)
							}
						}
						_ = file.Close()
					}
				}
			}
		}
		if q.Has("away") { // whoever connects is sent away at once
			f.away = q.Get("away") == "1"
		}
		if q.Has("drop") {
			for _, c := range f.conns {
				_ = c.Close()
			}
			f.conns = nil
		}
	}
}

func number(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

type remembering struct {
	net.Listener
	f *fake
}

func (l remembering) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.f.mu.Lock()
		away := l.f.away
		l.f.conns = append(l.f.conns, c)
		l.f.mu.Unlock()
		if !away {
			return c, nil
		}
		_ = c.Close()
	}
}

var (
	port  int
	prime *big.Int
)

func main() {
	raw, err := hex.DecodeString(primeHex)
	check(err)
	prime = new(big.Int).SetBytes(raw)
	f := &fake{folder: os.Args[1], signed: map[[8]byte]*person{}, waiting: map[string]tgtest.Session{}, scanned: map[[8]byte]*person{}, guess: map[[8]byte][2]*big.Int{},
		people: []*person{{ID: 501, Name: "first", Password: "cloud password"}, {ID: 502, Name: "second"}}}
	key, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	check(err)
	f.server = tgtest.NewServer(exchange.PrivateKey{RSA: key}, tgtest.UnpackInvoke(tgtest.HandlerFunc(func(s *tgtest.Server, req *tgtest.Request) error {
		out, err := f.answer(req)
		if known, ok := tgerr.As(err); ok {
			return s.SendErr(req, known)
		}
		if err != nil {
			return s.SendErr(req, tgerr.New(500, err.Error()))
		}
		return s.SendResult(req, out)
	})), tgtest.ServerOptions{DC: 2})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	control, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	port = l.Addr().(*net.TCPAddr).Port
	go func() { check(http.Serve(control, http.HandlerFunc(f.control))) }()
	public := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&key.PublicKey)})
	about, _ := json.Marshal(map[string]any{"Port": port, "Key": string(public), "Control": control.Addr().(*net.TCPAddr).Port})
	check(os.WriteFile(filepath.Join(f.folder, "fake.new"), about, 0o600))
	check(os.Rename(filepath.Join(f.folder, "fake.new"), filepath.Join(f.folder, "fake.json")))
	check(f.server.Serve(context.Background(), transport.ListenCodec(nil, remembering{l, f})))
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
