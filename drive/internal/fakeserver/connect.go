package fakeserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pohcee/procy-server/share/session"
)

// SessionBuilt tells whether the session module has its TLS yet. Until it has, tests use FakeDial and FakeAccept,
// which check the same things without TLS, so that the bytes are readable on the server.
func SessionBuilt() bool {
	_, err := session.ParseFingerprint("SHA256:" + strings.Repeat("A", 43))
	return err == nil || err.Error() != "not built yet"
}

// FakeKey is a person's or device's key for FakeDial and FakeAccept: a file of random bytes, made if it isn't there.
func FakeKey(path string) (session.Key, string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a test
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return session.Key{}, "", err
		}
		b = make([]byte, 32)
		_, _ = rand.Read(b)
		err = os.WriteFile(path, b, 0o600)
	}
	if err != nil {
		return session.Key{}, "", err
	}
	sum := sha256.Sum256(b)
	return session.Key{}, "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

// fakeHello is what FakeDial sends: the hello, and the keys that TLS would prove.
type fakeHello struct {
	Key    string `json:"key"`  // the person's
	Peer   string `json:"peer"` // the device's, as the person was told
	Target string `json:"target"`
}

func writeMessage(w io.Writer, v any) error {
	b, _ := json.Marshal(v)
	out := binary.BigEndian.AppendUint16(nil, uint16(len(b))) //nolint:gosec // G115: small
	_, err := w.Write(append(out, b...))
	return err
}

func readMessage(r io.Reader, v any) error {
	var n [2]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint16(n[:])
	if size > session.MaxMessage {
		return errors.New("message too long")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

type fakeConn struct{ io.ReadWriteCloser }

func (c fakeConn) CloseWrite() error {
	if w, ok := c.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return c.Close()
}

// FakeDial is session.Dial without TLS, for tests.
func FakeDial(_ context.Context, raw io.ReadWriteCloser, o session.DialOptions, key string) (session.Conn, error) {
	if err := writeMessage(raw, fakeHello{Key: key, Peer: o.PeerKey, Target: o.Hello.Target}); err != nil {
		_ = raw.Close()
		return nil, err
	}
	var a session.Answer
	if err := readMessage(raw, &a); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if !a.OK {
		_ = raw.Close()
		return nil, &session.Refused{Code: a.Code, Message: a.Message}
	}
	return fakeConn{raw}, nil
}

// fakeAccept is session.Accept without TLS.
func fakeAccept(ctx context.Context, raw io.ReadWriteCloser, own string, o session.AcceptOptions) (session.Conn, net.Conn, error) {
	var h fakeHello
	if err := readMessage(raw, &h); err != nil {
		return nil, nil, err
	}
	refuse := func(r *session.Refused) (session.Conn, net.Conn, error) {
		_ = writeMessage(raw, session.Answer{Code: r.Code, Message: r.Message})
		_ = raw.Close()
		return nil, nil, r
	}
	if h.Peer != own {
		return refuse(&session.Refused{Code: session.CodeWrongKey})
	}
	if r := o.Check(h.Key, session.Hello{Target: h.Target}); r != nil {
		return refuse(r)
	}
	up, err := o.Dial(ctx, h.Target)
	if err != nil {
		return refuse(&session.Refused{Code: session.CodeUnreachable, Message: err.Error()})
	}
	if err := writeMessage(raw, session.Answer{OK: true}); err != nil {
		_ = up.Close()
		return nil, nil, err
	}
	return fakeConn{raw}, up, nil
}

// ConnectDevice is a device for procy connect.
type ConnectDevice struct {
	ID, Name  string
	Org       string
	Encrypted bool // it said ConnectVersion 1 and its key
	Online    bool
	// DisconnectedAt is since when it is offline, as GET /clients/{id} says it; nil says nothing.
	DisconnectedAt *time.Time
	Key            string           // its fingerprint
	Tunnels        []map[string]any // its port tunnels, as the server lists them
	TunnelQ        []url.Values     // the tunnel requests
	key            session.Key
	// Resume is a device client that holds streams (ResumeVersion 1); HolderOptions are its limits.
	Resume        bool
	HolderOptions session.HolderOptions
	holder        *session.Holder
	// Links takes direct connections; nil refuses them.
	Links session.Links
}

// NewTLS starts a server with TLS, at https://127.0.0.1:PORT; CAFile has its certificate.
func NewTLS(t testing.TB) *Server {
	s := New(t)
	s.Server.Close()
	s.Server = httptest.NewTLSServer(s.Mux)
	return s
}

// CAFile writes the certificate of a server with TLS to a file, for PROCY_CA_FILE.
func (s *Server) CAFile(t testing.TB) string {
	path := filepath.Join(t.TempDir(), "ca.pem")
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Connect is the part of the server for procy connect and forward.
type Connect struct {
	s   *Server
	api *API

	mu sync.Mutex
	// Old has no route: 404 without Procy-Connect, as a server before connections.
	Old bool
	// Foreign answers every request with this status and without Procy-Connect, as a proxy or a portal.
	Foreign int
	// ForeignAnswers counts them.
	ForeignAnswers int
	// Refuse refuses the preflight with this code (403).
	Refuse string
	// RefuseSocket refuses the websocket before the upgrade (HTTPStatus, or 403) or in the answer.
	RefuseSocket string
	RefuseBefore bool
	HTTPStatus   int
	// RefuseMessage is the message of Refuse and RefuseSocket, in place of the usual one.
	RefuseMessage string
	// ServerMode answers mode server even for a device that is encrypted (a server that lies, or an old node).
	ServerMode bool
	// NoHalfClose answers mode server without half_close, and ignores procy's eof there, as a server before
	// half-close (0.31.0-rc.2) or a node too old for sessions.
	NoHalfClose bool
	// PreflightReason is the preflight's reason for a device that isn't encrypted; "" says none, as a server before it.
	PreflightReason string
	// eofs counts procy's eof frames.
	eofs int
	// LieKey names this device key in the answer instead of the device's.
	LieKey string
	// NamedKey names this device key in the preflight and the answer, as a server that lies about it throughout.
	NamedKey string
	// LieTarget names this target to the device instead of the person's.
	LieTarget string
	// End sends an end frame with this code once a connection is open.
	End string
	// LieText is added to the device's name, the user and the messages, as a server that hides terminal commands in them.
	LieText string
	// LieID answers the websocket for this device id instead of the one asked for; PreflightID the preflight.
	LieID, PreflightID string

	Devices    map[string]*ConnectDevice // by id
	Preflights int
	Sockets    int
	Queries    []url.Values // of the websockets
	Relayed    bytes.Buffer // what passed through the server, both ways, unless NoRecord
	NoRecord   bool
	Tunnels    int // tunnel requests (an old server's way)
	// RefuseTunnel refuses tunnel requests with this message (400).
	RefuseTunnel string
	// PublicPorts is the organization's public ports, as the server checks a tunnel request: "" or "open" allows
	// every one, "off" none, "list" those with an IP list of entries no wider than /8 (IPv4) or /32 (IPv6);
	// "unknown" is a setting the server couldn't read.
	PublicPorts string
	// Port22 is the port on this computer that the devices' port 22 leads to, for SSH; 0 is 22.
	Port22 int
	// RefusesServer is a device that refuses connections made by the server ([connections] accept_from_server).
	RefusesServer bool
	// Denied is a device id of the organization that the person may not see: GET /clients/{id} answers 403, as
	// the server does.
	Denied    string
	open      map[*websocket.Conn]*live
	listeners []net.Listener

	// Resume is an API process that serves /ws/resume: its answer says resume 1 for a device that holds streams.
	// Without it, the server is one before resuming: nothing of it in answers, no route.
	Resume bool
	// ResumeOld: /ws/resume answers 404 without Procy-Connect, as a server rolled back during a pause.
	ResumeOld bool
	// ResumeRefuse refuses attachments with this code: before the upgrade (ResumeHTTP, or 403) with
	// ResumeRefuseBefore, else in the answer.
	ResumeRefuse       string
	ResumeRefuseBefore bool
	ResumeHTTP         int
	// ResumeImpostor: what answers an attachment inside TLS proves another key than the device's (a server that
	// routes it elsewhere). ResumeCutHandshake cuts that many attachments in their TLS handshake, as a path that
	// breaks just then.
	ResumeImpostor     bool
	ResumeCutHandshake int
	// ResumeQueries and ResumeAuth are the queries and Authorization headers of the attempts to attach.
	ResumeQueries []url.Values
	ResumeAuth    []string
	// Direct is the organization's path for connections, in the answers; "" is a server from before direct connections.
	Direct string
	// Paths are what the devices reported of connections that asked to be direct, without the regular reports.
	Paths []session.PathReport
	// Offers counts the hellos that offered resuming; Hellos all hellos the devices read.
	Offers, Hellos int
	thaw           chan struct{}
	resumes        int
}

// live is an open websocket.
type live struct {
	end       func(code string) // sends an end with the code, and closes
	pause     func(code string) // sends a pause with the code, and closes
	resumable atomic.Bool       // the device made the connection resumable
	frozen    atomic.Bool       // nothing passes, no ping is answered: a path that died silently
}

// Connect adds procy connect to the server, with the device erp-gateway (p1) in o1, updated and online.
func (s *Server) Connect(a *API) *Connect {
	c := &Connect{s: s, api: a, Devices: map[string]*ConnectDevice{}, open: map[*websocket.Conn]*live{}, thaw: make(chan struct{})}
	c.AddDevice("p1", "erp-gateway", "o1", true)
	s.Mux.HandleFunc("/api/v1/connect", c.preflight)
	s.Mux.HandleFunc("/api/v1/ws/connect", c.socket)
	s.Mux.HandleFunc("/api/v1/ws/resume", c.resume)
	s.Mux.HandleFunc("GET /api/v1/me/ip", func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"ip": host}})
	})
	s.Mux.HandleFunc("GET /api/v1/clients/{id}", c.client)
	s.Mux.HandleFunc("PUT /api/v1/clients/{id}/tunnels", c.tunnel)
	return c
}

// API is the rest of the server.
func (c *Connect) API() *API { return c.api }

// Change lets a test change the server while it is used.
func (c *Connect) Change(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

// AddDevice adds a device, with a key of its own.
func (c *Connect) AddDevice(id, name, org string, encrypted bool) *ConnectDevice {
	d := &ConnectDevice{ID: id, Name: name, Org: org, Encrypted: encrypted, Online: true}
	dir, err := os.MkdirTemp("", "device")
	if err != nil {
		panic(err)
	}
	path := filepath.Join(dir, "device.key")
	if SessionBuilt() {
		k, err := session.LoadOrCreateKey(path)
		if err != nil {
			panic(err)
		}
		d.key, d.Key = k, k.Fingerprint()
	} else if _, d.Key, err = FakeKey(path); err != nil {
		panic(err)
	}
	_ = os.RemoveAll(dir)
	c.mu.Lock()
	c.Devices[id] = d
	c.mu.Unlock()
	c.api.Change(func() {
		c.api.Devices[org] = append(c.api.Devices[org], map[string]string{"id": id, "name": name})
	})
	return d
}

// OpenSockets returns the websockets that are open now.
func (c *Connect) OpenSockets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.open)
}

// EndAll ends every open connection with an end frame of this code, as the server does when the device's
// connection breaks (device_gone) or it stops (server_stopping).
func (c *Connect) EndAll(code string) {
	for _, l := range c.lives() {
		l.end(code)
	}
}

func (c *Connect) lives() []*live {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []*live
	for _, l := range c.open {
		all = append(all, l)
	}
	return all
}

// PauseAll stops as a server with resuming does (server_stopping), or as it does when the device's connection breaks
// (device_reconnecting): a pause frame and a close for resumable connections, an end frame (server_stopping or
// device_gone) for the others.
func (c *Connect) PauseAll(code string) {
	for _, l := range c.lives() {
		switch {
		case l.resumable.Load():
			l.pause(code)
		case code == "device_reconnecting":
			l.end("device_gone")
		default:
			l.end(code)
		}
	}
}

// CutAll breaks every websocket, as a load balancer or the network does.
func (c *Connect) CutAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ws := range c.open {
		_ = ws.NetConn().Close()
	}
}

// FreezeAll makes every open websocket silent: nothing passes and no ping is answered, as a path that died without
// a word (or a laptop's while it sleeps). CloseAll or Thaw ends it.
func (c *Connect) FreezeAll() {
	for _, l := range c.lives() {
		l.frozen.Store(true)
	}
}

// Thaw lets frozen websockets go on.
func (c *Connect) Thaw() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.thaw)
	c.thaw = make(chan struct{})
	for _, l := range c.open {
		l.frozen.Store(false)
	}
}

func (c *Connect) thawed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.thaw
}

// CloseAll ends every websocket and tunnel.
func (c *Connect) CloseAll() {
	c.Thaw()
	c.mu.Lock()
	defer c.mu.Unlock()
	for ws := range c.open {
		_ = ws.NetConn().Close()
	}
	for _, l := range c.listeners {
		_ = l.Close()
	}
}

// Holder is the device's holder of streams, made the first time.
func (c *Connect) Holder(id string) *session.Holder {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Devices[id].holderLocked()
}

func (d *ConnectDevice) holderLocked() *session.Holder {
	if d.holder == nil {
		d.holder = session.NewHolder(d.HolderOptions)
	}
	return d.holder
}

// RestartDevice restarts the device's client: every stream it holds is gone.
func (c *Connect) RestartDevice(id string) {
	c.mu.Lock()
	d := c.Devices[id]
	h := d.holder
	d.holder = nil
	c.mu.Unlock()
	if h != nil {
		h.Close()
	}
}

// ResumeCount returns the attempts to attach so far.
func (c *Connect) ResumeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ResumeQueries)
}

// Resumable returns how many open websockets carry a resumable stream.
func (c *Connect) Resumable() int {
	n := 0
	for _, l := range c.lives() {
		if l.resumable.Load() {
			n++
		}
	}
	return n
}

func refuseJSON(w http.ResponseWriter, status int, code, title string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]string{"code": code, "title": title}}})
}

var messages = map[string]string{
	"no_access":          "There is no such device, or you don't have access to it.",
	"forbidden":          "You may not open tunnels.",
	"unauthorized":       "The sign-in isn't valid.",
	"restricted_tunnels": "Rules limit your tunnels.",
	"device_offline":     "The device is offline.",
	"device_old":         "The device can't be reached encrypted to itself.",
	"node_updating":      "The server is being updated.",
	"not_allowed":        "The device doesn't allow this target.",
	"unreachable":        "The device can't reach the target.",
	"limit":              "Too many connections.",
	"signed_out":         "You signed out.",
	"device_gone":        "The device is gone.",
	"server_stopping":    "The server is stopping.",
	"device_refuses":     "erp-gateway doesn't accept connections from people's procy (its [connections] accept_people setting).",
}

// who checks the token and finds the device, as the server does for both routes.
func (c *Connect) who(w http.ResponseWriter, r *http.Request) (*ConnectDevice, bool) {
	org := c.orgOf(r)
	if org == "" {
		refuseJSON(w, 401, "unauthorized", messages["unauthorized"])
		return nil, false
	}
	d := c.Devices[r.URL.Query().Get("client_id")]
	if d == nil || d.Org != org {
		refuseJSON(w, 403, "no_access", messages["no_access"])
		return nil, false
	}
	return d, true
}

// orgOf returns the organization of the request's token, or "".
func (c *Connect) orgOf(r *http.Request) string {
	org := ""
	c.api.Change(func() { org = c.api.Tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] })
	return org
}

// client is GET /clients/{id}, with the connection state and tunnels of the devices of connect.
func (c *Connect) client(w http.ResponseWriter, r *http.Request) {
	org := c.orgOf(r)
	if org == "" {
		refuseJSON(w, 401, "", "unauthorized")
		return
	}
	id := r.PathValue("id")
	c.mu.Lock()
	if id == c.Denied {
		c.mu.Unlock()
		refuseJSON(w, 403, "", "Access denied to client(s) with ID(s): "+id)
		return
	}
	d := c.Devices[id]
	if d != nil && d.Org == org {
		state := "connected"
		if !d.Online {
			state = "disconnected"
		}
		out := map[string]any{"id": d.ID, "name": d.Name, "connection_state": state, "tunnels": append([]map[string]any{}, d.Tunnels...)}
		if d.DisconnectedAt != nil {
			out["disconnected_at"] = d.DisconnectedAt.UTC().Format(time.RFC3339)
		}
		c.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
		return
	}
	c.mu.Unlock()
	var found map[string]string
	c.api.Change(func() {
		for _, x := range c.api.Devices[org] {
			if x["id"] == id {
				found = x
			}
		}
	})
	if found == nil {
		refuseJSON(w, 404, "", "client not found")
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": found})
}

// tunnel is PUT /clients/{id}/tunnels: a port of this computer that leads to the target.
func (c *Connect) tunnel(w http.ResponseWriter, r *http.Request) {
	org := c.orgOf(r)
	if org == "" {
		refuseJSON(w, 401, "", "unauthorized")
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Tunnels++
	d := c.Devices[r.PathValue("id")]
	if d == nil || d.Org != org {
		refuseJSON(w, 404, "", "client not found")
		return
	}
	q := r.URL.Query()
	d.TunnelQ = append(d.TunnelQ, q)
	if c.RefuseTunnel != "" {
		refuseJSON(w, 400, "ERR_CODE_TUNNELS_DISABLED", c.RefuseTunnel)
		return
	}
	if c.refusePorts(w, q.Get("acl")) {
		return
	}
	if c.RefusesServer {
		refuseJSON(w, 409, "ERR_CODE_DEVICE_REFUSES_SERVER", d.Name+" doesn't accept connections made by the Procy server (its [connections] accept_from_server setting).")
		return
	}
	remote := q.Get("remote")
	target := remote
	if !strings.Contains(remote, ":") {
		target = net.JoinHostPort("127.0.0.1", remote)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		refuseJSON(w, 500, "", err.Error())
		return
	}
	go func() {
		for {
			down, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.Dial("tcp", target) //nolint:gosec // a test server dials the target its test chose
				if err != nil {
					_ = down.Close()
					return
				}
				relay(down.(*net.TCPConn), up.(*net.TCPConn))
			}()
		}
	}()
	c.listeners = append(c.listeners, l)
	host, port, _ := net.SplitHostPort(target)
	t := map[string]any{"id": strconv.Itoa(len(d.Tunnels) + 1), "lport": strconv.Itoa(l.Addr().(*net.TCPAddr).Port),
		"rport": port, "rhost": host, "acl": q.Get("acl"), "scheme": q.Get("scheme")}
	if !strings.Contains(remote, ":") {
		t["rhost"] = ""
	}
	d.Tunnels = append(d.Tunnels, t)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": t})
}

// Messages of the public ports refusals, as the server words them.
const (
	MsgPortsOff          = "Public ports are off in this organization. Connect with procy forward instead: procy forward DEVICE PORT."
	MsgPortsListRequired = "This organization allows public ports only with an IP list. Add the addresses that may connect."
	MsgPortsListTooWide  = "%s is wider than this organization allows (at most /8 for IPv4, /32 for IPv6)."
	MsgPortsUnknown      = "The server couldn't check this organization's public ports setting. Try again in a minute."
)

// refusePorts refuses a tunnel request with acl that PublicPorts doesn't allow, as the server does.
func (c *Connect) refusePorts(w http.ResponseWriter, acl string) bool {
	switch c.PublicPorts {
	case "off":
		refuseJSON(w, 403, "ERR_CODE_PUBLIC_PORTS_OFF", MsgPortsOff)
	case "unknown":
		refuseJSON(w, 503, "ERR_CODE_PUBLIC_PORTS_UNKNOWN", MsgPortsUnknown)
	case "list":
		if strings.TrimSpace(acl) == "" {
			refuseJSON(w, 400, "ERR_CODE_PUBLIC_PORTS_LIST_REQUIRED", MsgPortsListRequired)
			return true
		}
		for _, e := range strings.Split(acl, ",") {
			e = strings.TrimSpace(e)
			if !strings.Contains(e, "/") {
				continue
			}
			_, n, err := net.ParseCIDR(e)
			if err != nil {
				refuseJSON(w, 400, "ERR_CODE_INVALID_ACL", "not an address: "+e)
				return true
			}
			ones, bits := n.Mask.Size()
			if bits == 32 && ones < 8 || bits == 128 && ones < 32 {
				refuseJSON(w, 400, "ERR_CODE_PUBLIC_PORTS_LIST_TOO_WIDE", strings.Replace(MsgPortsListTooWide, "%s", e, 1))
				return true
			}
		}
		return false
	default:
		return false
	}
	return true
}

// direct is the direct part of an answer; without STUN servers, both ends are on this computer.
func (c *Connect) direct() map[string]any {
	return map[string]any{"path": c.Direct, "stun": []string{}}
}

func (c *Connect) preflight(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Foreign != 0 {
		c.ForeignAnswers++
		w.WriteHeader(c.Foreign)
		return
	}
	if c.Old {
		http.NotFound(w, r)
		return
	}
	c.Preflights++
	w.Header().Set("Procy-Connect", "1")
	d, ok := c.who(w, r)
	if !ok {
		return
	}
	if c.Refuse != "" {
		refuseJSON(w, 403, c.Refuse, cmpStr(c.RefuseMessage, messages[c.Refuse]))
		return
	}
	key := ""
	if d.Encrypted {
		key = cmpStr(c.NamedKey, d.Key)
	}
	data := map[string]any{
		"version": 1, "client_id": cmpStr(c.PreflightID, d.ID), "client_name": d.Name + c.LieText, "user": "user" + c.LieText, "encrypted": d.Encrypted,
		"device_key": key, "online": d.Online,
	}
	if c.Direct != "" {
		data["direct"] = c.direct()
	}
	if !d.Encrypted && c.PreflightReason != "" {
		data["reason"] = c.PreflightReason
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (c *Connect) socket(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	if foreign := c.Foreign; foreign != 0 {
		c.ForeignAnswers++
		c.mu.Unlock()
		w.WriteHeader(foreign)
		return
	}
	if c.Old {
		c.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	c.Sockets++
	q := r.URL.Query()
	c.Queries = append(c.Queries, q)
	connNumber := len(c.Queries)
	w.Header().Set("Procy-Connect", "1")
	d, ok := c.who(w, r)
	if !ok {
		c.mu.Unlock()
		return
	}
	if c.RefuseBefore {
		c.mu.Unlock()
		refuseJSON(w, cmpInt(c.HTTPStatus, 403), c.RefuseSocket, cmpStr(c.RefuseMessage, messages[c.RefuseSocket]))
		return
	}
	online, port22 := d.Online, c.Port22
	refuse, serverMode, lieKey, lieTarget, end := c.RefuseSocket, c.ServerMode, cmpStr(c.LieKey, c.NamedKey), c.LieTarget, c.End
	halfClose := !c.NoHalfClose
	resume := c.Resume && d.Resume
	lieText, lieID, nodeOld, refuseMessage := c.LieText, c.LieID, c.PreflightReason == "node_old", c.RefuseMessage
	c.mu.Unlock()

	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{"Procy-Connect": {"1"}})
	if err != nil {
		return
	}
	l, send, sendJSON := c.track(ws)
	defer c.untrack(ws)
	host := q.Get("host")
	if host == "" {
		host = "127.0.0.1"
	}
	target := net.JoinHostPort(host, q.Get("port"))
	// where a target is reached: port 22 is Port22
	reach := func(t string) string {
		if h, p, err := net.SplitHostPort(t); err == nil && p == "22" && port22 != 0 {
			return net.JoinHostPort(h, strconv.Itoa(port22))
		}
		return t
	}
	device := d.Encrypted && q.Get("key") != "" && !serverMode
	e2e := q.Get("end_to_end") == "1"
	if refuse == "" && !online {
		refuse = "device_offline" // the server knows it isn't connected
	}
	if refuse == "" && e2e && !d.Encrypted {
		refuse = "device_old"
		if nodeOld { // the device's node can't open sessions, as the real server says
			refuse = "node_updating"
		}
	}
	if refuse != "" {
		_ = sendJSON(map[string]any{"type": "answer", "v": 1, "ok": false, "code": refuse, "message": cmpStr(refuseMessage, messages[refuse]) + lieText})
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
		return
	}

	// The device: a pipe to its side of the session, or a plain connection to the target.
	var toDevice io.WriteCloser
	var fromDevice io.Reader
	var closeDevice func()
	answer := map[string]any{"type": "answer", "v": 1, "ok": true, "client_id": cmpStr(lieID, d.ID), "client_name": d.Name + lieText,
		"user": "user" + lieText, "connection_id": "conn-" + strconv.Itoa(connNumber)}
	c.mu.Lock()
	if c.Direct != "" {
		answer["direct"] = c.direct()
	}
	c.mu.Unlock()
	if device {
		answer["mode"], answer["device_key"] = "device", cmpStr(lieKey, d.Key)
		if resume {
			answer["resume"] = 1
		}
		person, deviceEnd := pipePair()
		toDevice, fromDevice, closeDevice = person, person, func() { _ = person.TCPConn.Close() }
		connectionID := answer["connection_id"].(string)
		o := c.acceptOptions(d, q.Get("key"), cmpStr(lieTarget, target), reach)
		if resume {
			c.mu.Lock()
			o.Holder, o.ConnectionID, o.Person = d.holderLocked(), connectionID, "user"
			c.mu.Unlock()
		}
		go func() {
			var inner session.Conn
			var up net.Conn
			var err error
			if SessionBuilt() {
				inner, up, err = session.Accept(context.Background(), deviceEnd, o)
			} else {
				inner, up, err = fakeAccept(context.Background(), deviceEnd, d.Key, o)
			}
			if err != nil {
				_ = deviceEnd.Close()
				return
			}
			_, resumable := inner.(*session.Stream)
			l.resumable.Store(resumable)
			relay(inner, up.(session.Conn))
			if !resumable {
				_ = deviceEnd.Close()
			} // as the device does: a resumable stream closes its attachment itself when it ends (its last ACK, END)
		}()
	} else {
		answer["mode"] = "server"
		if halfClose {
			answer["half_close"] = true
		}
		switch {
		case !d.Encrypted:
			answer["reason"] = "device_old"
		case q.Get("key") == "":
			answer["reason"] = "no_person_key"
		default:
			answer["reason"] = "node_old"
		}
		up, err := net.DialTimeout("tcp", reach(target), 10*time.Second) //nolint:gosec // a test server dials the target its test chose
		if err != nil {
			_ = sendJSON(map[string]any{"type": "answer", "v": 1, "ok": false, "code": "unreachable", "message": messages["unreachable"]})
			return
		}
		tc := up.(*net.TCPConn)
		toDevice, fromDevice, closeDevice = writeCloser{tc}, tc, func() { _ = tc.Close() }
	}
	defer closeDevice()
	if sendJSON(answer) != nil {
		return
	}
	if end != "" {
		go func() {
			time.Sleep(100 * time.Millisecond)
			_ = sendJSON(map[string]any{"type": "end", "code": end, "message": messages[end] + lieText})
			_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
			_ = ws.NetConn().Close()
		}()
	}
	c.pass(ws, l, send, sendJSON, toDevice, fromDevice, closeDevice, device || halfClose)
}

// pass relays between the websocket and the device until both ends are done. eof: procy's eof frame is passed on.
func (c *Connect) pass(ws *websocket.Conn, l *live, send func(int, []byte) error, sendJSON func(any) error,
	toDevice io.WriteCloser, fromDevice io.Reader, closeDevice func(), eof bool) {
	done := make(chan struct{})
	go func() { // device → procy
		defer close(done)
		b := make([]byte, 32<<10)
		for {
			n, err := fromDevice.Read(b)
			if n > 0 {
				c.wait(l)
				c.relayed(b[:n])
				if send(websocket.BinaryMessage, b[:n]) != nil {
					return
				}
			}
			if err != nil {
				_ = sendJSON(map[string]string{"type": "eof"})
				return
			}
		}
	}()
	inDone := make(chan struct{})
	go func() { // procy → device
		defer close(inDone)
		for {
			kind, b, err := ws.ReadMessage()
			if err != nil {
				closeDevice()
				return
			}
			c.wait(l)
			if kind == websocket.BinaryMessage {
				c.relayed(b)
				if _, err := toDevice.Write(b); err != nil {
					return
				}
				continue
			}
			// The server passes on procy's eof to a device session, and to a plain stream when it offered half_close;
			// a server before half-close ignores it there.
			var m struct{ Type string }
			if json.Unmarshal(b, &m) == nil && m.Type == "eof" {
				c.mu.Lock()
				c.eofs++
				c.mu.Unlock()
				if eof {
					_ = toDevice.Close()
				}
			}
		}
	}()
	<-done
	select {
	case <-inDone:
	case <-time.After(5 * time.Second):
	}
	_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
}

// track adds an open websocket, with its end and pause, and the functions that send on it.
func (c *Connect) track(ws *websocket.Conn) (*live, func(int, []byte) error, func(any) error) {
	var writing sync.Mutex
	send := func(kind int, b []byte) error {
		writing.Lock()
		defer writing.Unlock()
		return ws.WriteMessage(kind, b)
	}
	sendJSON := func(v any) error {
		b, _ := json.Marshal(v)
		return send(websocket.TextMessage, b)
	}
	closeWith := func(v any) {
		_ = sendJSON(v)
		writing.Lock()
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
		writing.Unlock()
		_ = ws.NetConn().Close()
	}
	l := &live{
		end:   func(code string) { closeWith(map[string]any{"type": "end", "code": code, "message": messages[code]}) },
		pause: func(code string) { closeWith(map[string]any{"type": "pause", "code": code}) },
	}
	ws.SetPingHandler(func(m string) error {
		if l.frozen.Load() {
			return nil
		}
		return ws.WriteControl(websocket.PongMessage, []byte(m), time.Now().Add(time.Second))
	})
	c.mu.Lock()
	c.open[ws] = l
	c.mu.Unlock()
	return l, send, sendJSON
}

func (c *Connect) untrack(ws *websocket.Conn) {
	c.mu.Lock()
	delete(c.open, ws)
	c.mu.Unlock()
	_ = ws.Close()
}

// wait holds a frozen websocket's bytes until it thaws.
func (c *Connect) wait(l *live) {
	for l.frozen.Load() {
		<-c.thawed()
	}
}

// acceptOptions are the device's side of a connection for the person's key, to target.
func (c *Connect) acceptOptions(d *ConnectDevice, personKey, target string, reach func(string) string) session.AcceptOptions {
	return session.AcceptOptions{
		Key: d.key, ALPN: session.ALPNPerson, Links: d.Links,
		Report: func(r session.PathReport) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.Paths = append(c.Paths, r)
		},
		Check: func(fp string, h session.Hello) *session.Refused {
			c.mu.Lock()
			c.Hellos++
			if h.Resume != nil {
				c.Offers++
			}
			c.mu.Unlock()
			if fp != personKey {
				return &session.Refused{Code: session.CodeWrongKey}
			}
			if h.Target != target {
				return &session.Refused{Code: session.CodeBadHello}
			}
			return nil
		},
		Dial: func(ctx context.Context, t string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", reach(t))
		},
	}
}

// otherKey is a device key of no device.
func otherKey() session.Key {
	dir, err := os.MkdirTemp("", "impostor")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	k, err := session.LoadOrCreateKey(filepath.Join(dir, "device.key"))
	if err != nil {
		panic(err)
	}
	return k
}

// resume is /ws/resume: the checks of a new connection, then an attachment of the stream that the device holds.
func (c *Connect) resume(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	if c.Old || c.ResumeOld || !c.Resume {
		c.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	c.ResumeQueries = append(c.ResumeQueries, q)
	c.ResumeAuth = append(c.ResumeAuth, r.Header.Get("Authorization"))
	c.resumes++
	connectionID := "conn-r" + strconv.Itoa(c.resumes)
	w.Header().Set("Procy-Connect", "1")
	d, ok := c.who(w, r)
	if !ok {
		c.mu.Unlock()
		return
	}
	if q.Get("key") == "" || q.Get("resume_of") == "" {
		c.mu.Unlock()
		refuseJSON(w, 400, "bad_request", "key and resume_of are required")
		return
	}
	if c.ResumeRefuseBefore {
		c.mu.Unlock()
		refuseJSON(w, cmpInt(c.ResumeHTTP, 403), c.ResumeRefuse, messages[c.ResumeRefuse])
		return
	}
	refuse, online, lieKey, port22 := c.ResumeRefuse, d.Online, cmpStr(c.LieKey, c.NamedKey), c.Port22
	impostor, cut := c.ResumeImpostor, c.ResumeCutHandshake > 0
	if cut {
		c.ResumeCutHandshake--
	}
	var holder *session.Holder
	if d.Resume {
		holder = d.holderLocked()
	}
	c.mu.Unlock()
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, http.Header{"Procy-Connect": {"1"}})
	if err != nil {
		return
	}
	l, send, sendJSON := c.track(ws)
	defer c.untrack(ws)
	host := q.Get("host")
	if host == "" {
		host = "127.0.0.1"
	}
	target := net.JoinHostPort(host, q.Get("port"))
	resumeOf := q.Get("resume_of")
	if refuse == "" && !online {
		refuse = "device_offline"
	}
	if refuse == "" {
		// The device checks the channel before it accepts it: its person key and target. A stream it doesn't hold
		// (any more) is for AcceptAttach to answer inside TLS: resume_closed after a clean end, else resume_unknown.
		if holder == nil {
			refuse = session.CodeResumeUnknown
		} else if pk, t, ok := holder.Find(resumeOf); ok && (pk != q.Get("key") || t != target) {
			refuse = session.CodeResumeUnknown
		}
	}
	if refuse != "" {
		_ = sendJSON(map[string]any{"type": "answer", "v": 1, "ok": false, "code": refuse, "message": messages[refuse]})
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
		return
	}
	reach := func(t string) string {
		if h, p, err := net.SplitHostPort(t); err == nil && p == "22" && port22 != 0 {
			return net.JoinHostPort(h, strconv.Itoa(port22))
		}
		return t
	}
	person, deviceEnd := pipePair()
	defer func() { _ = person.TCPConn.Close() }()
	o := c.acceptOptions(d, q.Get("key"), target, reach)
	o.Holder, o.ConnectionID, o.Person = holder, resumeOf, "user"
	l.resumable.Store(true)
	answer := map[string]any{"type": "answer", "v": 1, "ok": true, "mode": "device", "client_id": d.ID, "client_name": d.Name,
		"user": "user", "device_key": cmpStr(lieKey, d.Key), "connection_id": connectionID, "resume": 1, "resume_of": resumeOf}
	c.mu.Lock()
	if c.Direct != "" {
		answer["direct"] = c.direct()
	}
	c.mu.Unlock()
	if sendJSON(answer) != nil {
		return
	}
	if cut { // the person's first TLS message arrives; then the path breaks
		_, _, _ = ws.ReadMessage()
		_ = ws.NetConn().Close()
		return
	}
	if impostor {
		o.Key = otherKey()
	}
	go func() {
		if err := session.AcceptAttach(context.Background(), deviceEnd, o, resumeOf); err != nil {
			_ = deviceEnd.Close()
		}
	}()
	c.pass(ws, l, send, sendJSON, person, person, func() { _ = person.TCPConn.Close() }, true)
}

func (c *Connect) relayed(b []byte) {
	c.mu.Lock()
	if !c.NoRecord {
		c.Relayed.Write(b)
	}
	c.mu.Unlock()
}

// Seen returns what passed through the server.
func (c *Connect) Seen() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.Relayed.Bytes())
}

// EOFs returns how many eof frames procy sent.
func (c *Connect) EOFs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eofs
}

// Counts returns the preflights, websockets and tunnel requests so far.
func (c *Connect) Counts() (preflights, sockets, tunnels int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Preflights, c.Sockets, c.Tunnels
}

// LastQuery returns the query of the last websocket.
func (c *Connect) LastQuery() url.Values {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.Queries) == 0 {
		return nil
	}
	return c.Queries[len(c.Queries)-1]
}

type writeCloser struct{ c *net.TCPConn }

func (w writeCloser) Write(b []byte) (int, error) { return w.c.Write(b) }
func (w writeCloser) Close() error                { return w.c.CloseWrite() }

// relay copies both ways, passing on the end of each direction.
func relay(a, b session.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(b, a); _ = b.CloseWrite() }()
	go func() { defer wg.Done(); _, _ = io.Copy(a, b); _ = a.CloseWrite() }()
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// pipePair is a loopback TCP connection between the server's relay and the device (an unbuffered pipe could stall
// TLS 1.3). The person's end's Close only ends its writing, as an eof frame does.
func pipePair() (person *personEnd, device *net.TCPConn) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer func() { _ = l.Close() }()
	got := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		got <- c
	}()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		panic(err)
	}
	return &personEnd{c.(*net.TCPConn)}, (<-got).(*net.TCPConn)
}

type personEnd struct{ *net.TCPConn }

// Close ends the writing toward the device; reading ends when the device ends.
func (p *personEnd) Close() error { return p.CloseWrite() }

// EchoServer listens on 127.0.0.1 and sends back what it gets, ending its writing when the reading ends. It
// returns the port.
func EchoServer(t testing.TB) int {
	return TargetServer(t, func(c *net.TCPConn) {
		_, _ = io.Copy(c, c)
		_ = c.CloseWrite()
	})
}

// TargetServer listens on 127.0.0.1 and runs serve for each connection. It returns the port.
func TargetServer(t testing.TB, serve func(*net.TCPConn)) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				serve(c.(*net.TCPConn))
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func cmpInt(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

func cmpStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
