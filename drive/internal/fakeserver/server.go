package fakeserver

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Request is one of the computer.
type Request struct {
	Op      string  `json:"op"`
	Path    string  `json:"path"`
	To      string  `json:"to"`
	Replace bool    `json:"replace"`
	Offset  int64   `json:"offset"`
	Length  int64   `json:"length"`
	Size    int64   `json:"size"`
	MTime   int64   `json:"mtime"`
	Expect  *Expect `json:"expect"`
}

// Point is a moment of a request at which a test can do something.
type Point string

// The points.
const (
	Asked    Point = "asked"    // before anything is done
	Data     Point = "data"     // after each part of a put
	Received Point = "received" // all of a put, before it is saved
	Done     Point = "done"     // before the answer
)

// What a Hook can have the server do. Any other error is the answer.
var (
	ErrCut    = errors.New("cut the connection")
	ErrSilent = errors.New("never answer")
)

// Open is the first frame of a drive.
type Open struct {
	Type         string `json:"type"`
	Kind         string `json:"kind"`
	ClientID     string `json:"client_id"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	CredentialID int64  `json:"credential_id"`
	KeyID        int64  `json:"key_id"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	Drive        struct {
		Share     string `json:"share"`
		Path      string `json:"path"`
		ReadOnly  bool   `json:"read_only"`
		Computer  string `json:"computer"`
		MountedAs string `json:"mounted_as"`
		App       string `json:"app"`
	} `json:"drive"`
}

// Limits of the server, as in the ready frame.
type Limits struct {
	ReadWindow, WriteStart, MaxData int64
	MaxRequests                     int
	CreditStep                      int64 // gives the credit of a put in pieces of this size; 0: at once
}

// Server is the fake one.
type Server struct {
	*httptest.Server
	Storage *Storage
	Limits  Limits
	Mux     *http.ServeMux
	ReadOnly,
	NotEncrypted bool
	// InPlace rewrites files that are there as some devices need it: a save that breaks off leaves them damaged.
	InPlace bool
	Delay   time.Duration // of each frame, each way: half a round trip

	// Auth is asked before a connection is accepted. A status other than 0 refuses it.
	Auth func(*http.Request) int
	// SignIn runs between open and ready. An error frame or exit is up to it; an error ends the connection.
	SignIn func(*Conn, Open) error

	signing  sync.Mutex
	mu       sync.Mutex
	hook     func(Point, *Request, int64) error
	conns    map[*Conn]struct{}
	requests []Request
	state    string
	down     bool

	Frames atomic.Int64 // data frames of puts
	Opened atomic.Int64 // how many connections got to ready
	Active atomic.Int64 // requests under way
	Most   atomic.Int64 // of them at once
}

// New starts a server, which ends with the test.
func New(t testing.TB) *Server {
	s := &Server{
		Storage: NewStorage(), Mux: http.NewServeMux(), conns: map[*Conn]struct{}{},
		Limits: Limits{ReadWindow: 4 << 20, WriteStart: 256 << 10, MaxData: 256 << 10, MaxRequests: 32},
	}
	s.Mux.HandleFunc("/api/v1/ws/remote-sessions", s.serve)
	s.Server = httptest.NewServer(s.Mux)
	t.Cleanup(func() {
		s.Cut()
		s.Close()
	})
	return s
}

// Socket is the address for drives.
func (s *Server) Socket() string {
	return "ws" + strings.TrimPrefix(s.URL, "http") + "/api/v1/ws/remote-sessions"
}

// Hook sets what happens at each point. n is how much of a put has come. Nil ends it.
func (s *Server) Hook(f func(p Point, r *Request, n int64) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = f
}

// Once has the server do err at the first such point, and then nothing more.
func (s *Server) Once(p Point, op string, err error) <-chan struct{} {
	hit := make(chan struct{})
	var once sync.Once
	s.Hook(func(at Point, r *Request, _ int64) error {
		res := error(nil)
		if at == p && r.Op == op {
			once.Do(func() { res = err; close(hit) })
		}
		return res
	})
	return hit
}

func (s *Server) at(p Point, r *Request, n int64) error {
	s.mu.Lock()
	h := s.hook
	s.mu.Unlock()
	if h == nil {
		return nil
	}
	return h(p, r, n)
}

// Settled runs f while no sign-in is under way, so that a test may look at what SignIn wrote.
func (s *Server) Settled(f func()) {
	s.signing.Lock()
	defer s.signing.Unlock()
	f()
}

// Cut breaks all connections.
func (s *Server) Cut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.ws.NetConn().Close()
	}
}

// Down refuses all connections, and Cuts those there are.
func (s *Server) Down(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
	if down {
		s.Cut()
	}
}

// Exit ends all drives with a reason.
func (s *Server) Exit(reason string) {
	s.mu.Lock()
	conns := make([]*Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.JSON(map[string]string{"type": "exit", "reason": reason})
		_ = c.ws.NetConn().Close()
	}
}

// Requests returns what was asked since the last call.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.requests
	s.requests = nil
	return r
}

// State returns the last state frame.
func (s *Server) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Conn is one connection.
type Conn struct {
	Account string // that signed in; "user" if SignIn sets none
	s       *Server
	ws      *websocket.Conn
	writing sync.Mutex

	mu    sync.Mutex
	calls map[uint32]*call
}

type call struct {
	ctx    context.Context
	cancel context.CancelFunc
	data   chan []byte
	credit chan int64
}

// JSON sends a text frame.
func (c *Conn) JSON(v any) error {
	time.Sleep(c.s.Delay)
	c.writing.Lock()
	defer c.writing.Unlock()
	return c.ws.WriteJSON(v)
}

// Binary sends a binary frame as it is.
func (c *Conn) Binary(b []byte) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	return c.ws.WriteMessage(websocket.BinaryMessage, b)
}

// Receive reads a text frame of the sign-in.
func (c *Conn) Receive(v any) error { return c.ws.ReadJSON(v) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	down := s.down
	s.mu.Unlock()
	status := 0
	if s.Auth != nil {
		status = s.Auth(r)
	}
	if down {
		status = http.StatusBadGateway
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close() //nolint:errcheck // a test server
	c := &Conn{s: s, ws: ws, calls: map[uint32]*call{}}
	s.mu.Lock()
	s.conns[c] = struct{}{}
	down = s.down // since it was let in: then Down didn't know it
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.mu.Lock()
		for _, a := range c.calls {
			a.cancel()
		}
		c.mu.Unlock()
	}()
	var open Open
	if down || ws.ReadJSON(&open) != nil {
		return
	}
	if s.SignIn != nil {
		// One at a time, and what it did is visible to who sees Opened.
		s.signing.Lock()
		err := s.SignIn(c, open)
		s.signing.Unlock()
		if err != nil {
			return
		}
	}
	l := s.Limits
	s.Opened.Add(1)
	if c.JSON(map[string]any{"type": "ready", "username": cmp.Or(c.Account, "user"), "drive": map[string]any{
		"protocol": 1, "id": "d1", "read_only": s.ReadOnly || open.Drive.ReadOnly, "encrypted": !s.NotEncrypted,
		"case_sensitive": !s.Storage.FoldCase, "read_window": l.ReadWindow, "write_start": l.WriteStart,
		"max_data": l.MaxData, "max_requests": l.MaxRequests,
	}}) != nil {
		return
	}
	over := make(chan struct{})
	defer close(over)
	go func() {
		for {
			select {
			case <-time.After(2 * time.Second): // as the server does, only more often
				_ = ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			case <-over:
				return
			}
		}
	}()
	for {
		kind, b, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.TextMessage {
			c.text(b)
		} else if !c.take(b) {
			_ = c.JSON(map[string]string{"type": "error", "code": "bad_request", "message": "not understood"})
			return
		}
	}
}

func (c *Conn) text(b []byte) {
	var f struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(b, &f)
	switch f.Type {
	case "ping":
		_ = c.JSON(map[string]string{"type": "pong"})
	case "state":
		c.s.mu.Lock()
		c.s.state = string(b)
		c.s.mu.Unlock()
	case "disconnect":
		_ = c.JSON(map[string]string{"type": "exit", "reason": "disconnected"})
		_ = c.ws.Close()
	}
}

// Frame builds a binary frame.
func Frame(kind byte, id uint32, payload []byte) []byte {
	b := binary.BigEndian.AppendUint32([]byte{kind}, id)
	return append(b, payload...)
}

// take handles a frame. It is false if the computer broke the rules.
func (c *Conn) take(b []byte) bool {
	if len(b) < 5 || int64(len(b)) > c.s.Limits.MaxData+5 {
		return false
	}
	kind, id, payload := b[0], binary.BigEndian.Uint32(b[1:]), b[5:]
	c.mu.Lock()
	a := c.calls[id]
	c.mu.Unlock()
	if kind != 1 {
		if a == nil {
			return true
		}
		switch kind {
		case 2:
			a.data <- payload
		case 3:
			close(a.data)
		case 4:
			a.credit <- int64(binary.BigEndian.Uint32(payload))
		case 5:
			a.cancel()
		default:
			return false
		}
		return true
	}
	var r Request
	if json.Unmarshal(payload, &r) != nil || a != nil {
		return false
	}
	a = &call{data: make(chan []byte, 4096), credit: make(chan int64, 4096)}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	c.mu.Lock()
	if len(c.calls) >= c.s.Limits.MaxRequests {
		c.mu.Unlock()
		return false
	}
	c.calls[id] = a
	c.mu.Unlock()
	c.s.mu.Lock()
	c.s.requests = append(c.s.requests, r)
	c.s.mu.Unlock()
	go c.answer(id, a, &r)
	return true
}

func (c *Conn) answer(id uint32, a *call, r *Request) {
	s := c.s
	defer a.cancel()
	if n := s.Active.Add(1); n > s.Most.Load() {
		s.Most.Store(n)
	}
	gone := sync.OnceFunc(func() { s.Active.Add(-1) })
	defer gone()
	time.Sleep(s.Delay)
	res, err := c.do(id, a, r)
	if err == nil || errors.As(err, new(*Failure)) {
		if e := s.at(Done, r, r.Size); e != nil {
			err = e
		}
	}
	var f *Failure
	switch {
	case errors.Is(err, ErrCut):
		_ = c.ws.NetConn().Close()
		return
	case errors.Is(err, ErrSilent):
		return
	case errors.Is(err, context.Canceled):
		res = map[string]any{"error": Failure{Code: "canceled"}}
	case errors.As(err, &f):
		res = map[string]any{"error": f}
	case err != nil:
		res = map[string]any{"error": Failure{Code: "failed", Message: err.Error()}}
	}
	out, _ := json.Marshal(res)
	time.Sleep(s.Delay)
	c.mu.Lock()
	delete(c.calls, id)
	c.mu.Unlock()
	gone()
	_ = c.Binary(Frame(1, id, out))
}

func (c *Conn) do(id uint32, a *call, r *Request) (any, error) {
	s := c.s
	if err := s.at(Asked, r, 0); err != nil {
		return nil, err
	}
	for _, p := range []string{r.Path, r.To} {
		if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains("/"+p+"/", "/../") || strings.Contains(p, "//") {
			return nil, fail("bad_request")
		}
	}
	st := s.Storage
	st.mu.Lock()
	defer st.mu.Unlock()
	switch r.Op {
	case "list":
		all, err := st.list(r.Path)
		if err != nil {
			return nil, err
		}
		st.mu.Unlock()
		defer st.mu.Lock()
		for len(all) > 0 {
			n := min(len(all), 500)
			b, _ := json.Marshal(all[:n])
			if err := c.Binary(Frame(2, id, b)); err != nil {
				return nil, ErrCut
			}
			all = all[n:]
		}
		return map[string]any{}, nil
	case "space":
		return map[string]any{"total": int64(1) << 40, "free": int64(1) << 39}, nil
	case "read":
		return c.read(id, a, r)
	case "put":
		return c.put(id, a, r)
	}
	if s.ReadOnly && r.Op != "stat" {
		return nil, fail("read_only")
	}
	e, err := st.small(r)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return map[string]any{}, nil
	}
	return map[string]any{"entry": e}, nil
}

// read is called with the storage locked.
func (c *Conn) read(id uint32, a *call, r *Request) (any, error) {
	st := c.s.Storage
	e, err := st.stat(r.Path)
	if err != nil {
		return nil, err
	}
	if e.Dir {
		return nil, fail("is_dir")
	}
	if err := st.met(r.Path, r.Expect); err != nil {
		return nil, err
	}
	data := st.files[st.key(r.Path)].data
	st.mu.Unlock()
	defer st.mu.Lock()
	data = data[min(r.Offset, int64(len(data))):]
	if r.Length > 0 && r.Length < int64(len(data)) {
		data = data[:r.Length]
	}
	credit, sent := c.s.Limits.ReadWindow, int64(0)
	for len(data) > 0 {
		for credit == 0 {
			select {
			case n := <-a.credit:
				credit += n
			case <-a.ctx.Done():
				return nil, a.ctx.Err()
			}
		}
		n := min(int64(len(data)), credit, c.s.Limits.MaxData)
		if err := c.Binary(Frame(2, id, data[:n])); err != nil {
			return nil, ErrCut
		}
		data, credit, sent = data[n:], credit-n, sent+n
		if err := c.s.at(Data, r, sent); err != nil {
			return nil, err
		}
		select {
		case m := <-a.credit:
			credit += m
		case <-a.ctx.Done():
			return nil, a.ctx.Err()
		default:
		}
	}
	return map[string]any{"entry": e}, nil
}

// put is called with the storage locked.
func (c *Conn) put(id uint32, a *call, r *Request) (any, error) {
	st := c.s.Storage
	if c.s.ReadOnly {
		return nil, fail("read_only")
	}
	if err := st.met(r.Path, r.Expect); err != nil {
		return nil, err
	}
	old := st.files[st.key(r.Path)]
	st.mu.Unlock()
	allowed := c.s.Limits.WriteStart
	var data []byte
	whole, locked := false, false
	if c.s.InPlace {
		defer func() {
			if n := st.files[st.key(r.Path)]; !whole && len(data) > 0 && n != nil && n == old {
				st.clock += int64(time.Second)
				n.data, n.mtime = append(data, make([]byte, r.Size+1-int64(len(data)))...), st.clock
			}
		}()
	}
	defer func() {
		if !locked {
			st.mu.Lock()
		}
	}()
	for {
		var b []byte
		var ok bool
		select {
		case b, ok = <-a.data:
		case <-a.ctx.Done():
			return nil, a.ctx.Err()
		}
		if !ok {
			break
		}
		if allowed -= int64(len(b)); allowed < 0 {
			return nil, ErrCut
		}
		c.s.Frames.Add(1)
		data = append(data, b...)
		if err := c.s.at(Data, r, int64(len(data))); err != nil {
			return nil, err
		}
		allowed += int64(len(b))
		step := c.s.Limits.CreditStep
		if step == 0 {
			step = int64(len(b))
		}
		for left := int64(len(b)); left > 0; left -= step {
			credit := Frame(4, id, binary.BigEndian.AppendUint32(nil, uint32(min(step, left)))) //nolint:gosec // G115: small
			if c.s.Delay == 0 {
				_ = c.Binary(credit)
			} else {
				time.AfterFunc(2*c.s.Delay, func() { _ = c.Binary(credit) })
			}
		}
	}
	if int64(len(data)) != r.Size {
		return nil, fail("bad_request")
	}
	if err := c.s.at(Received, r, r.Size); err != nil {
		return nil, err
	}
	st.mu.Lock()
	locked = true
	e, err := st.commit(r, data)
	whole = true
	if err != nil {
		return nil, err
	}
	return map[string]any{"entry": e}, nil
}
