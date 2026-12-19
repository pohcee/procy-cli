package remote

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/pohcee/procy-cli/drive/internal/netcfg"
)

// Phase is what a Client is doing.
type Phase string

// The phases.
const (
	Connecting Phase = "connecting"
	Connected  Phase = "connected"
	Waiting    Phase = "waiting" // until the next try
	Stopped    Phase = "stopped" // until Retry, as a person has to do something
)

// State is how a Client is.
type State struct {
	Phase Phase
	Info  Info  // of the last connection
	Err   error // why it isn't connected
	Next  time.Time
}

// Options of New.
type Options struct {
	URL    string // ws:// or wss://
	Target Target
	// Header returns what authorizes the next connection.
	Header  func(context.Context) (http.Header, error)
	TLS     *tls.Config       // may be nil
	Asker   Asker             // may be nil; see Retry
	OnState func(State)       // may be nil; must not call the Client
	Check   func(*Info) error // may be nil; refuses a connection before it is used
	Log     *slog.Logger

	times *times
}

// Quick returns the options with short waits, for tests.
func (o Options) Quick() Options {
	o.times = &times{
		silence: 5 * time.Second, quiet: 200 * time.Millisecond, dead: 400 * time.Millisecond, write: 5 * time.Second,
		small: 2 * time.Second, progress: 2 * time.Second, abandoned: 300 * time.Millisecond, offline: time.Second,
		firstWait: 10 * time.Millisecond, lastWait: 50 * time.Millisecond, slowWait: 300 * time.Millisecond,
		dial: 2 * time.Second, answer: 2 * time.Second,
	}
	return o
}

// Client is a drive on a server. It connects again whenever the connection breaks.
type Client struct {
	o     Options
	t     *times
	log   *slog.Logger
	d     *dialer
	stats Stats

	mu      sync.Mutex
	conn    *conn
	state   State
	changed chan struct{} // closed when state changes
	offline time.Time     // since when requests wait in vain
	asker   Asker
	retry   chan struct{}

	unsavedFiles int
	unsavedBytes int64
	tellUnsaved  chan struct{}
}

// New returns a Client. Run connects it.
func New(o Options) *Client {
	c := &Client{
		o: o, t: o.times, log: o.Log, asker: o.Asker, changed: make(chan struct{}),
		retry: make(chan struct{}, 1), tellUnsaved: make(chan struct{}, 1), offline: time.Now(),
		state: State{Phase: Connecting},
	}
	if c.t == nil {
		t := defaultTimes
		c.t = &t
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	c.d = &dialer{
		url: o.URL, header: o.Header, target: o.Target, check: o.Check, t: c.t, stats: &c.stats,
		client: wsDialer(o.TLS, c.t.dial),
	}
	return c
}

// Stats returns what passed since New.
func (c *Client) Stats() *Stats { return &c.stats }

// State returns how the client is, and a channel that is closed when that changes.
func (c *Client) State() (State, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state, c.changed
}

func (c *Client) set(s State, conn *conn) {
	c.mu.Lock()
	if c.conn != nil && conn == nil {
		c.offline = time.Now()
	}
	if s.Phase != Connected {
		s.Info = c.state.Info
	}
	c.conn, c.state = conn, s
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
	if c.o.OnState != nil {
		c.o.OnState(s)
	}
}

// Retry connects at once. asker answers the questions of the next sign-in, and is forgotten after it. It may be nil.
func (c *Client) Retry(asker Asker) {
	c.mu.Lock()
	if asker != nil {
		c.asker = asker
	}
	c.mu.Unlock()
	select {
	case c.retry <- struct{}{}:
	default:
	}
}

// Run keeps the drive connected until ctx ends.
func (c *Client) Run(ctx context.Context) {
	fails := 0
	var slow *ConnectError
	for ctx.Err() == nil {
		c.mu.Lock()
		asker := c.asker
		c.asker = nil
		c.mu.Unlock()
		select {
		case <-c.retry: // it asked for what happens now
		default:
		}
		c.set(State{Phase: Connecting, Err: slowErr(slow)}, nil)
		conn, err := c.d.open(ctx, asker)
		if err == nil {
			fails, slow = 0, nil
			since := time.Now()
			c.log.Info("connected", "drive", conn.info.ID)
			c.set(State{Phase: Connected, Info: conn.info}, conn)
			err = c.serve(ctx, conn)
			if time.Since(since) < c.t.lastWait {
				fails = 1 // a server that hangs up each time isn't asked without a pause
			}
		}
		if ctx.Err() != nil {
			break
		}
		c.log.Info("not connected", "err", err)
		wait, stop := c.pause(fails, err)
		fails++
		if !errors.As(err, &slow) {
			slow = nil
		}
		s := State{Phase: Waiting, Err: err, Next: time.Now().Add(wait)}
		var timer <-chan time.Time
		if stop {
			s.Phase, s.Next = Stopped, time.Time{}
		} else {
			t := time.NewTimer(wait)
			defer t.Stop()
			timer = t.C
		}
		c.set(s, nil)
		select {
		case <-timer:
		case <-c.retry:
		case <-ctx.Done():
		}
	}
	c.set(State{Phase: Stopped, Err: context.Cause(ctx)}, nil)
}

func slowErr(e *ConnectError) error {
	if e == nil {
		return nil
	}
	return e
}

// pause returns how long to wait before the next try, and whether there is none without a person.
func (c *Client) pause(fails int, err error) (time.Duration, bool) {
	var refused *ConnectError
	var exit *ExitError
	switch {
	case errors.Is(err, ErrNobody):
		return 0, true
	case errors.As(err, &refused) && refused.Stop:
		return 0, true
	case errors.As(err, &exit) && (exit.Reason == "disconnected" || exit.Reason == "access_lost"):
		return 0, true
	}
	wait := min(c.t.firstWait<<min(fails, 20), c.t.lastWait)
	if refused != nil && refused.Slow {
		wait = c.t.slowWait
	}
	// Not all computers at once after the server was away.
	return wait/2 + rand.N(wait), false //nolint:gosec // G404: no secret
}

// serve runs a connection until it ends.
func (c *Client) serve(ctx context.Context, conn *conn) error {
	stop := context.AfterFunc(ctx, func() {
		_ = conn.writeText(map[string]string{"type": "disconnect"})
		conn.end(ctx.Err())
	})
	defer stop()
	go c.report(conn)
	return conn.run()
}

// SetUnsaved says how much isn't saved yet, for the list of drives on the server.
func (c *Client) SetUnsaved(files int, bytes int64) {
	c.mu.Lock()
	same := c.unsavedFiles == files && c.unsavedBytes == bytes
	c.unsavedFiles, c.unsavedBytes = files, bytes
	c.mu.Unlock()
	if same {
		return
	}
	select {
	case c.tellUnsaved <- struct{}{}:
	default:
	}
}

// report sends the numbers of SetUnsaved, not more than once a second.
func (c *Client) report(conn *conn) {
	told := [2]int64{}
	for {
		c.mu.Lock()
		now := [2]int64{int64(c.unsavedFiles), c.unsavedBytes}
		c.mu.Unlock()
		if now != told {
			if conn.writeText(map[string]any{"type": "state", "unsaved_files": now[0], "unsaved_bytes": now[1]}) != nil {
				return
			}
			told = now
			select {
			case <-time.After(time.Second):
			case <-conn.done:
				return
			}
		}
		select {
		case <-c.tellUnsaved:
		case <-conn.done:
			return
		}
	}
}

// connected returns the connection, and waits a moment for one: short breaks shouldn't fail what a program does.
func (c *Client) connected(ctx context.Context) (*conn, error) {
	for {
		c.mu.Lock()
		conn, changed, s := c.conn, c.changed, c.state
		left := c.t.offline - time.Since(c.offline)
		c.mu.Unlock()
		if conn != nil && conn.cause() == nil {
			return conn, nil
		}
		if conn != nil { // Run hasn't noticed yet
			left = c.t.offline
		}
		if s.Phase == Stopped || left <= 0 {
			if s.Err != nil {
				return nil, fmt.Errorf("%w: %w", ErrOffline, s.Err)
			}
			return nil, ErrOffline
		}
		t := time.NewTimer(left)
		select {
		case <-changed:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}

// WaitConnected waits until the drive is connected, however long that takes.
func (c *Client) WaitConnected(ctx context.Context) error {
	for {
		s, changed := c.State()
		if s.Phase == Connected {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

const maxTries = 4

// again runs a request that may be done twice until it has an answer, over several connections if needed.
func (c *Client) again(ctx context.Context, do func(*conn) error) error {
	for try := 1; ; try++ {
		conn, err := c.connected(ctx)
		if err != nil {
			return err
		}
		if err = do(conn); !errors.Is(err, ErrLost) || try == maxTries {
			return err
		}
	}
}

func (c *Client) small(ctx context.Context, r *request) (res *answer, _ error) {
	if err := errors.Join(checkPath(r.Path), checkPath(r.To)); err != nil {
		return nil, err
	}
	err := c.again(ctx, func(conn *conn) (err error) {
		res, err = conn.do(ctx, r)
		return err
	})
	return res, err
}

func entryOf(res *answer, err error) (*Entry, error) {
	if err != nil {
		return nil, err
	}
	if res.Entry == nil || res.Entry.Size < 0 {
		return nil, errProtocol
	}
	return res.Entry, nil
}

// List returns what is in a folder.
func (c *Client) List(ctx context.Context, path string) (entries []Entry, _ error) {
	if err := checkPath(path); err != nil {
		return nil, err
	}
	err := c.again(ctx, func(conn *conn) (err error) {
		entries, err = conn.list(ctx, path)
		return err
	})
	return entries, err
}

// Stat returns a file or folder.
func (c *Client) Stat(ctx context.Context, path string) (*Entry, error) {
	return entryOf(c.small(ctx, &request{Op: "stat", Path: path}))
}

// Space returns the size of the storage, and what is free. Both are 0 if it doesn't say.
func (c *Client) Space(ctx context.Context) (total, free int64, err error) {
	res, err := c.small(ctx, &request{Op: "space"})
	if err != nil {
		return 0, 0, err
	}
	return res.Total, res.Free, nil
}

// SetTime sets when a file was changed. It answers CodeChanged if the file isn't as expect says.
func (c *Client) SetTime(ctx context.Context, path string, mtime int64, expect *Expect) (*Entry, error) {
	r := &request{Op: "set_time", Path: path, MTime: mtime, Expect: expect}
	if expect == nil {
		return entryOf(c.small(ctx, r))
	}
	var now *Entry
	res, err := c.lost(ctx, r, func() (done bool, err error) {
		now, err = c.Stat(ctx, path)
		return err == nil && now.Size == expect.Size && now.MTime != expect.MTime && SameTime(mtime, now.MTime), err
	})
	if err == nil && res.Entry == nil {
		return now, nil
	}
	return entryOf(res, err)
}

// lost runs a request that must not just be done twice. check finds out after ErrLost whether it was done.
func (c *Client) lost(ctx context.Context, r *request, check func() (done bool, err error)) (*answer, error) {
	if err := errors.Join(checkPath(r.Path), checkPath(r.To)); err != nil {
		return nil, err
	}
	for try := 1; ; try++ {
		conn, err := c.connected(ctx)
		if err != nil {
			return nil, err
		}
		res, err := conn.do(ctx, r)
		if try > 1 && Code(err) != "" { // refused, perhaps because the first one was done after the check
			if done, err := check(); done && err == nil {
				return &answer{}, nil
			}
		}
		if !errors.Is(err, ErrLost) || try == maxTries {
			return res, err
		}
		if done, err := check(); done || err != nil {
			return &answer{}, err
		}
	}
}

// Mkdir makes a folder.
func (c *Client) Mkdir(ctx context.Context, path string) error {
	_, err := c.lost(ctx, &request{Op: "mkdir", Path: path}, func() (bool, error) {
		e, err := c.Stat(ctx, path)
		if Code(err) == CodeNotFound {
			return false, nil
		}
		return err == nil && e.Dir, err
	})
	return err
}

// Remove deletes a file, or an empty folder if dir is set.
func (c *Client) Remove(ctx context.Context, path string, dir bool) error {
	op := "remove"
	if dir {
		op = "rmdir"
	}
	return c.remove(ctx, &request{Op: op, Path: path})
}

// RemoveIf deletes a file that is still as expected. Else the error is CodeChanged.
func (c *Client) RemoveIf(ctx context.Context, path string, expect *Expect) error {
	return c.remove(ctx, &request{Op: "remove", Path: path, Expect: expect})
}

func (c *Client) remove(ctx context.Context, r *request) error {
	_, err := c.lost(ctx, r, func() (bool, error) {
		_, err := c.Stat(ctx, r.Path)
		if Code(err) == CodeNotFound {
			return true, nil
		}
		return false, err
	})
	return err
}

// Rename gives a file or folder another path. If the file that it replaces isn't as expect says, the error is CodeChanged;
// nil is anything.
func (c *Client) Rename(ctx context.Context, from, to string, replace bool, expect *Expect) (*Entry, error) {
	res, err := c.lost(ctx, &request{Op: "rename", Path: from, To: to, Replace: replace, Expect: expect}, func() (bool, error) {
		_, err := c.Stat(ctx, from)
		if Code(err) != CodeNotFound {
			return false, err
		}
		_, err = c.Stat(ctx, to)
		return err == nil, err
	})
	if err != nil {
		return nil, err
	}
	if res.Entry == nil {
		return c.Stat(ctx, to)
	}
	return entryOf(res, nil)
}

// Read passes a part of a file to each, in order. length 0 is up to the end. A read that breaks off goes on where it was
// if expect says which version of the file it is.
func (c *Client) Read(ctx context.Context, path string, off, length int64, expect *Expect, each func([]byte) error) (e *Entry, _ error) {
	if err := checkPath(path); err != nil {
		return nil, err
	}
	var done int64
	err := c.again(ctx, func(conn *conn) error {
		left := length
		if length > 0 {
			if left = length - done; left == 0 {
				return nil // all of it came, only not the answer
			}
		}
		n, entry, err := conn.read(ctx, path, off+done, left, expect, each)
		done += n
		e = entry
		if errors.Is(err, ErrLost) && expect == nil && done > 0 {
			return fmt.Errorf("%w: %v", ErrOffline, err) // what follows could be from another version
		}
		return err
	})
	return e, err
}

// ErrUnknown: nobody knows whether a file was saved, not saved or damaged. Stat tells.
var ErrUnknown = errors.New("it isn't known whether the file was saved")

// Put saves a file. It is sent once: after an ErrUnknown the caller has to find out what became of it.
func (c *Client) Put(ctx context.Context, path string, size, mtime int64, expect *Expect, from io.ReaderAt) (*Entry, error) {
	if err := checkPath(path); err != nil {
		return nil, err
	}
	conn, err := c.connected(ctx)
	if err != nil {
		return nil, err
	}
	e, err := conn.put(ctx, &request{Op: "put", Path: path, Size: size, MTime: mtime, Expect: expect}, from)
	if errors.Is(err, ErrLost) || errors.Is(err, ErrTimeout) {
		return nil, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	return e, err
}

// wsDialer goes through the proxy of this computer, trusting the certificates of netcfg, or tls if it isn't nil.
func wsDialer(tls *tls.Config, timeout time.Duration) *websocket.Dialer {
	if tls != nil {
		return &websocket.Dialer{
			Proxy: http.ProxyFromEnvironment, TLSClientConfig: tls, HandshakeTimeout: timeout,
			ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10,
		}
	}
	d, err := netcfg.Dialer()
	if err != nil {
		fail := func(context.Context, string, string) (net.Conn, error) { return nil, err }
		d = &websocket.Dialer{NetDialContext: fail, NetDialTLSContext: fail}
	}
	d.HandshakeTimeout = timeout
	return d
}
