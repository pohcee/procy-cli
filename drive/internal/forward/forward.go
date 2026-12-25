// Package forward makes a port of a device reachable on this computer: it listens on 127.0.0.1 and ::1, and opens a
// connection through the Procy server for each local one.
package forward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/plain"
	"github.com/pohcee/procy-cli/drive/internal/tunnel"
)

// Options of a forward. Out gets the lines about it; Notes (else Out) what changes while it runs.
type Options struct {
	connect.Options
	Local int // the port on this computer; 0 = one that is free
	Notes io.Writer
	// Wait is how long the start, and each new connection, waits for a server or device that is away for a moment;
	// 0 doesn't wait.
	Wait time.Duration
}

// maxWaiting is how many local connections may wait at once; more are closed at once.
var maxWaiting atomic.Int64

func init() { maxWaiting.Store(32) }

// SetMaxWaiting changes how many connections may wait, for tests, until the function it returns is called.
func SetMaxWaiting(n int) (restore func()) {
	old := maxWaiting.Swap(int64(n))
	return func() { maxWaiting.Store(old) }
}

// Forward is a port of this computer that leads to the device.
type Forward struct {
	Port int
	Info connect.Info
	// Tunnel is the port tunnel that the connections go through, on a server too old to connect through a sign-in.
	Tunnel *tunnel.Tunnel

	o         Options
	device    *connect.Device
	listeners []net.Listener
	open      func(context.Context) (io.ReadWriteCloser, connect.Info, error) // one connection

	mu        sync.Mutex
	conns     map[io.Closer]struct{}
	locals    int  // local connections open
	waiting   int  // local connections that wait for the server or the device
	encrypted bool // as last said
	stopped   error
	stop      chan struct{}
	once      sync.Once
}

// Listen checks the device and listens. A refusal, an old server or a device that can't be encrypted to with end to
// end are an *connect.Error, and nothing listens.
func Listen(ctx context.Context, a *auth.Auth, o Options) (*Forward, error) {
	notes := o.Notes
	if notes == nil {
		notes = o.Out
	}
	o.Pauses = notes
	d, err := connect.PrepareWaiting(ctx, a, o.Options, connect.Patience{Limit: o.Wait, Out: notes}, true)
	var old *connect.Error
	if errors.As(err, &old) && old.Exit == connect.ExitOldServer {
		return listenTunnel(ctx, a, o)
	}
	if err != nil {
		return nil, err
	}
	info := d.Info()
	f := &Forward{Info: info, o: o, device: d, conns: map[io.Closer]struct{}{}, stop: make(chan struct{}), encrypted: info.Encrypted}
	f.open = func(ctx context.Context) (io.ReadWriteCloser, connect.Info, error) {
		s, err := d.Open(ctx)
		if err != nil {
			return nil, connect.Info{}, err
		}
		return s, s.Info, nil
	}
	if err := f.listen(o.Local); err != nil {
		return nil, err
	}
	f.tell(connect.Connected(info))
	return f, nil
}

// listenTunnel forwards through a port tunnel, on a server too old to connect through a sign-in. It is never used
// for end to end (connect.Prepare says ExitNotE2E then).
func listenTunnel(ctx context.Context, a *auth.Auth, o Options) (*Forward, error) {
	id, err := connect.Resolve(ctx, a, o.Options)
	if err != nil {
		return nil, err
	}
	s, err := a.Server(ctx)
	if err != nil {
		return nil, err
	}
	s4, err := tunnel.ServerIPv4(s)
	if err != nil {
		return nil, err
	}
	t, err := tunnel.Open(ctx, s, s4, id, o.Device, o.Host, o.Port)
	var refused *tunnel.Error
	if errors.As(err, &refused) {
		code := refused.Code
		if code == "" {
			code = "tunnel"
		}
		return nil, &connect.Error{Exit: connect.ExitRefused, Code: code, Message: plain.Text(refused.Message)}
	}
	if err != nil {
		return nil, err
	}
	info := connect.Info{ClientID: id, ClientName: o.Device}
	f := &Forward{Info: info, Tunnel: t, o: o, conns: map[io.Closer]struct{}{}, stop: make(chan struct{})}
	f.open = func(ctx context.Context) (io.ReadWriteCloser, connect.Info, error) {
		c, err := (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, "tcp", t.Addr())
		if err != nil {
			return nil, info, fmt.Errorf("can't reach the tunnel on %s: %w", t.Addr(), err)
		}
		return c, info, nil
	}
	if err := f.listen(o.Local); err != nil {
		return nil, err
	}
	if o.Out != nil {
		_, _ = fmt.Fprintln(o.Out, plain.Text(fmt.Sprintf(
			"This Procy server can't connect through a sign-in yet. Using a tunnel on %s, open to %s only.", t.Addr(), t.Address)))
		_, _ = fmt.Fprintln(o.Out, f.Line())
	}
	return f, nil
}

// Line is the second line about a forward.
func (f *Forward) Line() string {
	return fmt.Sprintf("localhost:%d → %s %s        Ctrl+C to stop", f.Port, plain.Text(f.Info.ClientName), plain.Text(f.o.Target()))
}

func (f *Forward) tell(first string) {
	if f.o.Out == nil {
		return
	}
	if !f.o.Quiet {
		_, _ = fmt.Fprintln(f.o.Out, first)
	} else if !f.Info.Encrypted {
		_, _ = fmt.Fprintln(f.o.Out, connect.Sentence(f.Info))
	}
	_, _ = fmt.Fprintln(f.o.Out, f.Line())
}

func (f *Forward) note(format string, args ...any) {
	w := f.o.Notes
	if w == nil {
		w = f.o.Out
	}
	if w != nil {
		_, _ = fmt.Fprintln(w, plain.Text(fmt.Sprintf(format, args...))) // messages of the server among them
	}
}

// listen is net.Listen; tests replace it.
var listen = net.Listen

// inUse is a port that another program has.
func inUse(port int) error {
	return &connect.Error{Exit: connect.ExitError, Code: "port_in_use", Message: fmt.Sprintf(
		"Port %d is in use on this computer. Choose another with --local.", port)}
}

// listen listens on 127.0.0.1 and ::1, on port, or on one free port on both if it is 0.
func (f *Forward) listen(port int) error {
	if port < 0 || port > 65535 {
		return &connect.Error{Exit: connect.ExitError, Code: "bad_request", Message: "--local has to be a port from 0 to 65535."}
	}
	for try := 0; ; try++ {
		v4, err := listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) || isInUse(err) {
				return inUse(port)
			}
			return &connect.Error{Exit: connect.ExitError, Code: "listen", Message: "Can't listen on this computer: " + err.Error()}
		}
		got := v4.Addr().(*net.TCPAddr).Port
		v6, err := listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(got)))
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) || isInUse(err) {
				_ = v4.Close()
				if port == 0 && try < 10 {
					continue // another one for both
				}
				return inUse(got)
			}
			f.listeners = []net.Listener{v4} // no IPv6 here
		} else {
			f.listeners = []net.Listener{v4, v6}
		}
		f.Port = got
		return nil
	}
}

// Serve accepts connections until ctx ends, Close is called, or the sign-in or the access is gone; then the
// listeners and every connection are closed. It returns nil when ctx ended or Close was called.
func (f *Forward) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-f.stop:
		}
		f.shut(nil)
	}()
	var wg sync.WaitGroup
	for _, l := range f.listeners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, err := l.Accept()
				if err != nil {
					f.shut(nil)
					return
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					f.serve(ctx, c)
				}()
			}
		}()
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

// Active returns how many connections are open.
func (f *Forward) Active() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.locals
}

// Close stops the forward.
func (f *Forward) Close() error {
	f.shut(nil)
	return nil
}

// shut closes the listeners and every connection, once; why is what Serve returns.
func (f *Forward) shut(why error) {
	f.once.Do(func() {
		f.mu.Lock()
		f.stopped = why
		conns := make([]io.Closer, 0, len(f.conns))
		for c := range f.conns {
			conns = append(conns, c)
		}
		f.mu.Unlock()
		close(f.stop)
		for _, l := range f.listeners {
			_ = l.Close()
		}
		// At once: a connection that goes on after a break finishes for a moment when closed (its last
		// acknowledgements, or ABORT to the device), each at the same time as the others.
		var wg sync.WaitGroup
		for _, c := range conns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = c.Close()
			}()
		}
		wg.Wait()
	})
}

func (f *Forward) track(c io.Closer) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.stop:
		return false
	default:
	}
	f.conns[c] = struct{}{}
	return true
}

func (f *Forward) untrack(c io.Closer) {
	f.mu.Lock()
	delete(f.conns, c)
	f.mu.Unlock()
}

// fatal stops the forward for an error that ends every connection.
func (f *Forward) fatal(err error) bool {
	var e *connect.Error
	if !errors.As(err, &e) || !connect.Fatal(e) {
		return false
	}
	exit := connect.ExitError
	if e.Code == connect.CodeDeviceRefuses {
		exit = connect.ExitRefused // as at the start: the device's settings, not a failure
	}
	f.shut(&connect.Error{Exit: exit, Code: e.Code, Message: e.Message})
	return true
}

func (f *Forward) serve(ctx context.Context, local net.Conn) {
	if !f.track(local) {
		_ = local.Close()
		return
	}
	f.mu.Lock()
	f.locals++
	f.mu.Unlock()
	defer func() {
		f.untrack(local)
		_ = local.Close()
		f.mu.Lock()
		f.locals--
		f.mu.Unlock()
	}()
	s, info, held, err := f.openWaiting(ctx, local.(*net.TCPConn))
	if err != nil {
		if ctx.Err() != nil || f.fatal(err) || errors.Is(err, errHungUp) {
			return
		}
		f.note("Error: %s", message(err))
		return
	}
	if !f.track(s) {
		_ = s.Close()
		return
	}
	defer f.untrack(s)
	defer func() { _ = s.Close() }()
	f.mu.Lock()
	changed := info.Encrypted != f.encrypted
	f.encrypted = info.Encrypted
	f.mu.Unlock()
	if changed {
		f.note("%s", connect.Sentence(info))
	}
	if len(held) > 0 {
		if _, err := s.Write(held); err != nil {
			return
		}
	}
	relay(local.(*net.TCPConn), s)
	st, ok := s.(*connect.Stream)
	if !ok {
		return
	}
	switch kind, e := st.End(); {
	case kind == connect.Passing && ctx.Err() == nil:
		// This connection is lost; the forward stays, and the next ones wait for the server or the device.
		f.device.Seen()
		f.note("The connection to %s was lost: %s The forward stays; new connections wait for it.", f.Info.ClientName, e.Message)
	case e != nil && !f.fatal(e):
		f.note("Error: %s", e.Message)
	}
}

// errHungUp: the local program closed its connection while it waited.
var errHungUp = errors.New("the local program hung up")

// openWaiting opens a connection for local, and waits for a server or device that is away for a moment (Options.Wait):
// local is held meanwhile, and what it sends is kept, to be sent first. The waiting ends at once when the local
// program hangs up. A port tunnel (an old server) doesn't wait.
func (f *Forward) openWaiting(ctx context.Context, local *net.TCPConn) (io.ReadWriteCloser, connect.Info, []byte, error) {
	if f.device == nil || f.o.Wait <= 0 {
		s, info, err := f.open(ctx)
		return s, info, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var h *holder
	reserved := false
	p := connect.Patience{Limit: f.o.Wait, Began: func(err error, limit time.Duration) {
		first, ok := f.reserve()
		if !ok {
			f.note("Too many connections wait for %s; this one is closed.", f.Info.ClientName)
			cancel()
			return
		}
		reserved = true
		if first {
			f.note("%s", connect.Line(err, limit))
		}
		h = hold(local, cancel)
	}}
	s, err := f.device.OpenWaiting(ctx, p)
	var held []byte
	gone := false
	if h != nil {
		held, gone = h.stop()
	}
	if reserved {
		f.release()
	}
	if gone {
		if s != nil {
			_ = s.Close()
		}
		return nil, connect.Info{}, nil, errHungUp
	}
	if err != nil {
		return nil, connect.Info{}, nil, err
	}
	return s, s.Info, held, nil
}

// reserve counts one more waiting connection, unless there are too many; first: none waited before it.
func (f *Forward) reserve() (first, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if int64(f.waiting) >= maxWaiting.Load() {
		return false, false
	}
	f.waiting++
	return f.waiting == 1, true
}

func (f *Forward) release() {
	f.mu.Lock()
	f.waiting--
	f.mu.Unlock()
}

// Waiting returns how many connections wait for the server or the device.
func (f *Forward) Waiting() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waiting
}

// maxHeld is the most that is kept of what a waiting local program sends; then it isn't read until the connection
// is open.
const maxHeld = 1 << 20

// holder reads what a local program sends while its connection waits, to tell when it hangs up.
type holder struct {
	c    *net.TCPConn
	buf  []byte
	gone bool
	done chan struct{}
}

func hold(c *net.TCPConn, hungUp func()) *holder {
	h := &holder{c: c, done: make(chan struct{})}
	go func() {
		defer close(h.done)
		b := make([]byte, 32<<10)
		for len(h.buf) < maxHeld {
			n, err := c.Read(b)
			h.buf = append(h.buf, b[:n]...)
			if err != nil {
				var ne net.Error
				if !errors.As(err, &ne) || !ne.Timeout() {
					h.gone = true // its end, or a broken connection: it isn't waiting any more
					hungUp()
				}
				return
			}
		}
	}()
	return h
}

// stop stops reading, and returns what was read and whether the program hung up.
func (h *holder) stop() ([]byte, bool) {
	_ = h.c.SetReadDeadline(time.Now())
	<-h.done
	_ = h.c.SetReadDeadline(time.Time{})
	return h.buf, h.gone
}

func message(err error) string {
	var e *connect.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

// relay copies both ways, passing on the end of each direction, until both have ended or one breaks.
func relay(local *net.TCPConn, s io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() {
		_, err := io.Copy(s, local)
		if w, ok := s.(interface{ CloseWrite() error }); ok && err == nil {
			_ = w.CloseWrite()
		} else {
			_ = s.Close()
		}
		done <- struct{}{}
	}()
	go func() {
		_, err := io.Copy(local, s)
		if err == nil {
			_ = local.CloseWrite()
		} else {
			_ = local.Close()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}
