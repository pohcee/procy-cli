package connect

// Resuming: a connection encrypted to the device survives a break of its path (a server restart, a node update, the
// load balancer's cut, the device's or this computer's network). The device holds its side for a while (its hold
// time); procy attaches again, through any node, with a full check by the server and a new TLS handshake with the
// same keys, and both ends send what the other missed (share/session). The application sees a stall, never a gap.
//
// Only when the server's answer says resume >= 1 and the device agrees; PROCY_RESUME=0 turns it off. The keeper of a
// stream attaches again after every end of its websocket, except after the server's end frame, until the stream is
// attached, has ended, or the hold time and 15 s more have passed. Only then does Stream.End say Passing, and the
// retry of a shell or a copy acts: a shell or a copy is never repeated while its stream may still go on.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pohcee/procy-server/share/session"
	"golang.org/x/term"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/netcfg"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// EnvResume is the setting that turns resuming off: PROCY_RESUME=0.
const EnvResume = "PROCY_RESUME"

// resumeOn tells whether procy offers resuming.
func resumeOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvResume))) {
	case "0", "off", "no", "false":
		return false
	}
	return true
}

// times are those of resuming. Tests shorten them.
type times struct {
	// ping and silence are of a resumable stream's websocket: shorter than other connections', so that a dead path
	// is seen well within the device's hold time.
	ping, silence time.Duration
	// beyondHold is how long after the device's hold time procy still tries: the device counts the hold from when
	// it saw the drop, which may be later than here.
	beyondHold time.Duration
	// firstTry and maxTry bound the pause between attempts: 0.25 s doubling to 2 s, with jitter.
	firstTry, maxTry time.Duration
	// quietPause is how long a pause is said nothing about.
	quietPause time.Duration
	// closeWait bounds what Close does for a paused stream that didn't end both directions: one attempt to attach,
	// to end it with ABORT.
	closeWait time.Duration
	// After the program ended both directions: ackGrace is how long Close waits for the stream's last
	// acknowledgements when every byte written is known to have arrived (only an acknowledgement of the end is in
	// doubt); dataWait how long when bytes written may not have arrived yet.
	ackGrace, dataWait time.Duration
	// abortFlush is how long an ABORT may take to go out before the process may end.
	abortFlush time.Duration
	// Of the sleep watcher (sleep.go): how often it looks, how far the wall clock must run ahead, and how soon a
	// websocket must answer after a sleep.
	watchEvery, sleptOver, probeWait time.Duration
}

var timesNow atomic.Pointer[times]

func init() {
	timesNow.Store(&times{ping: 10 * time.Second, silence: 20 * time.Second, beyondHold: 15 * time.Second,
		firstTry: 250 * time.Millisecond, maxTry: 2 * time.Second, quietPause: 3 * time.Second, closeWait: 3 * time.Second,
		ackGrace: time.Second, dataWait: 10 * time.Second, abortFlush: 500 * time.Millisecond,
		watchEvery: 2 * time.Second, sleptOver: 5 * time.Second, probeWait: 5 * time.Second})
}

func tm() *times { return timesNow.Load() }

const (
	// parallelTries is how many attempts of one device's streams run at once (a forward's connections).
	parallelTries = 4
)

// codeResumeUnsupported is procy's own: the server has no /ws/resume (it was rolled back during the pause).
const codeResumeUnsupported = "resume_unsupported"

// keeper attaches a resumable stream again after its path broke.
type keeper struct {
	d        *Device
	s        *Stream
	rs       *session.Stream
	resumeOf string // the stream's first connection, as the server knows it
	peerKey  string // the device's key, pinned at the first connection

	mu     sync.Mutex
	ws     *wsConn // the current attachment's websocket
	done   bool    // the keeper decided how the stream ended
	kind   Kind
	result *Error
	woke   bool // this computer slept: the reason of the pause

	stop    chan struct{} // Close was called
	stopped sync.Once
	nudge   chan struct{} // try at once (this computer woke up)
	exited  chan struct{}
}

func newKeeper(d *Device, s *Stream, rs *session.Stream, resumeOf, peerKey string, ws *wsConn) *keeper {
	return &keeper{d: d, s: s, rs: rs, resumeOf: resumeOf, peerKey: peerKey, ws: ws,
		stop: make(chan struct{}), nudge: make(chan struct{}, 1), exited: make(chan struct{})}
}

func (k *keeper) current() *wsConn {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ws
}

func (k *keeper) closing() bool {
	select {
	case <-k.stop:
		return true
	default:
		return false
	}
}

// run keeps the stream attached until it ends.
func (k *keeper) run() {
	defer close(k.exited)
	watch(k)
	defer unwatch(k)
	for {
		select {
		case <-k.rs.Done():
			return
		case <-k.rs.Detached():
		}
		select {
		case <-k.rs.Done():
			return
		default:
		}
		ws := k.current()
		if e := ws.endErr(); e != nil {
			// The server ended it (access lost, signed out, a transfer limit): final, never attached again. The
			// server tells the device to drop its side.
			k.finish(Classify(e), e)
			k.abort()
			return
		}
		if k.closing() && !k.s.gracefulEnd() {
			k.abortPaused()
			return
		}
		if !k.pause(k.why(ws)) {
			return
		}
	}
}

// why is what the person is told of a pause.
func (k *keeper) why(ws *wsConn) string {
	k.mu.Lock()
	woke := k.woke
	k.woke = false
	k.mu.Unlock()
	switch code := ws.pauseCode(); {
	case code == "server_stopping":
		return "server restarting"
	case code == "device_reconnecting":
		return "device reconnecting"
	case woke:
		return "this computer was asleep"
	case code != "":
		return "server paused it"
	}
	return "connection lost"
}

// pause attaches again; false when the stream has ended.
func (k *keeper) pause(why string) bool {
	began := time.Now()
	hold := k.rs.Hold()
	if hold <= 0 {
		hold = session.DefaultHold
	}
	deadline := began.Add(hold + tm().beyondHold)
	k.d.notes.paused(k, why)
	unauthorized := 0
	var last *Error
	for {
		if k.closing() && !k.s.gracefulEnd() {
			k.d.notes.over(k, false)
			k.abortPaused()
			return false
		}
		if !k.d.gate.enter(k, deadline) {
			if k.closing() && !k.s.gracefulEnd() {
				continue
			}
			break // the deadline passed while waiting, or the stream ended
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		err := k.d.resume(ctx, k)
		cancel()
		k.d.gate.leave(err == nil, err != nil)
		if err == nil {
			k.d.seen.mark()
			k.d.notes.over(k, true)
			return true
		}
		e := asError(err)
		if e.Code == "unauthorized" {
			unauthorized++
		}
		select {
		case <-k.rs.Done(): // the device refused inside TLS: the stream has ended
			k.d.notes.over(k, false)
			k.finish(endKind(e, k.rs), e)
			return false
		default:
		}
		if !attachAgain(e, unauthorized) {
			k.d.notes.over(k, false)
			k.finish(endKind(e, k.rs), e)
			k.abort()
			return false
		}
		if last == nil || time.Now().Before(deadline) {
			last = e // not an attempt that the deadline cut short: it says nothing new
		}
		if !time.Now().Before(deadline) {
			break
		}
	}
	k.d.notes.over(k, false)
	select {
	case <-k.rs.Done():
		return false
	default:
	}
	msg := fmt.Sprintf("The connection to %s couldn't be continued within %s.", plain.Text(k.s.Info.ClientName), seconds(hold+tm().beyondHold))
	if last != nil {
		msg = strings.TrimSuffix(msg, ".") + ": " + sentence(last.Message)
	}
	if last != nil && last.Code == session.CodeWrongKey {
		// The last attempts met another key than the device's: said as such, and final (a new connection would
		// trust the key that the server names then).
		k.finish(Final, &Error{Exit: ExitRefused, Code: session.CodeWrongKey, Message: msg})
	} else {
		k.finish(Passing, &Error{Exit: ExitError, Code: CodeNetwork, Passing: true, Message: msg})
	}
	k.abort()
	return false
}

// dialBudget is the memory of this process's resumable streams: what they keep to send again, and their windows.
// Each stream gives its part back when it ends.
var dialBudget = session.NewBudget(session.DefaultDialMemory)

// abort ends the stream at once, and waits a moment for its ABORT to go out to the device (the stream sends it in
// the background): the process may end right after, and the device would hold the stream for its hold time.
func (k *keeper) abort() {
	ws := k.current()
	before := ws.writes.Load()
	attached := true
	select {
	case <-k.rs.Detached():
		attached = false
	default:
	}
	k.rs.Abort()
	if !attached {
		return
	}
	// ABORT is the last write of the stream, but the stream's writer may still be writing before it (a FIN): wait
	// for a write after Abort and then a quiet moment, at most abortFlush.
	limit := time.Now().Add(tm().abortFlush)
	last, quietSince := before, time.Now()
	for !ws.isClosed() && time.Now().Before(limit) {
		time.Sleep(2 * time.Millisecond)
		if n := ws.writes.Load(); n != last {
			last, quietSince = n, time.Now()
		} else if last != before && time.Since(quietSince) >= abortQuiet {
			return
		}
	}
}

// abortQuiet is how long no write must follow the last one for ABORT to count as gone out.
const abortQuiet = 30 * time.Millisecond

// keyUnproven is an attempt to attach that met another key than the device's, named by the server or presented in
// the handshake. Nothing was sent; it is a failed attempt, not an end: whoever relays the attachment can present any
// key, and one forged attempt mustn't end the stream.
func keyUnproven(message string) *Error {
	return &Error{Exit: ExitRefused, Code: session.CodeWrongKey, Passing: true, Message: message}
}

// abortPaused ends a paused stream for Close: one quick attempt to attach, so that ABORT tells the device to close
// its side now, instead of holding it.
func (k *keeper) abortPaused() {
	ctx, cancel := context.WithTimeout(context.Background(), tm().closeWait-tm().closeWait/4)
	_ = k.d.resume(ctx, k)
	cancel()
	k.finish(Closed, nil)
	k.abort()
}

// finish says how the stream ended, once, before it is ended.
func (k *keeper) finish(kind Kind, e *Error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.done {
		return
	}
	k.done, k.kind, k.result = true, kind, e
}

// endError is the error that ended the stream, once the keeper has seen the end; nil for an end by this computer.
func (k *keeper) endError() *Error {
	select {
	case <-k.rs.Done():
		select { // the keeper decides at once when the stream ended
		case <-k.exited:
		case <-time.After(2 * time.Second):
		}
	default:
	}
	_, e := k.end()
	return e
}

// end is how the stream ended (Stream.End).
func (k *keeper) end() (Kind, *Error) {
	k.mu.Lock()
	done, kind, result := k.done, k.kind, k.result
	k.mu.Unlock()
	if done {
		return kind, result
	}
	select {
	case <-k.rs.Done():
	default:
		return Closed, nil // still running: closed by this computer
	}
	err := k.rs.Err()
	switch {
	case err == nil, errors.Is(err, session.ErrAborted), errors.Is(err, io.EOF):
		// A clean end, or the device's side ended it by intent (the service reset its connection).
		return Closed, nil
	case errors.Is(err, net.ErrClosed): // Close or Abort here
		return Closed, nil
	}
	var r *session.Refused
	if errors.As(err, &r) {
		e := refusal(r.Code, r.Message, false)
		return endKind(e, k.rs), e
	}
	return Final, &Error{Exit: ExitError, Code: CodeNetwork, Message: "The connection to " + plain.Text(k.s.Info.ClientName) +
		" ended: " + err.Error() + "."}
}

// close ends the stream for Close.
func (k *keeper) close() {
	k.stopped.Do(func() { close(k.stop) })
	select {
	case <-k.rs.Done():
		return
	default:
	}
	attached := true
	select {
	case <-k.rs.Detached():
		attached = false
	default:
	}
	switch {
	case k.s.gracefulEnd():
		// Both directions ended here: the stream finishes by itself, perhaps after a cut, while the keeper attaches
		// it again. The program doesn't wait for that long.
		_ = k.rs.Close()
		k.finishing()
	case attached:
		k.finish(Closed, nil)
		k.abort() // ABORT: the device closes its side at once
	default:
		k.nudgeNow()
		select {
		case <-k.exited:
		case <-time.After(tm().closeWait):
		}
		k.finish(Closed, nil)
		k.abort()
	}
}

// finishing waits a moment for a stream whose program ended both directions: for its last acknowledgements while
// every byte written has arrived (ackGrace), longer while bytes written may not have arrived yet (dataWait). Then it
// ends the stream: a clean end, unless written bytes are still in doubt.
func (k *keeper) finishing() {
	began := time.Now()
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-k.rs.Done():
			return
		case <-t.C:
		}
		kept := k.rs.Stats().Kept
		waited := time.Since(began)
		switch {
		case kept == 0 && waited >= tm().ackGrace:
			k.finish(Closed, nil) // only the acknowledgement of the end may be lost: the device has every byte
			k.abort()
			return
		case kept > 0 && waited >= tm().dataWait:
			k.finish(Passing, &Error{Exit: ExitError, Code: CodeNetwork, Passing: true, Message: fmt.Sprintf(
				"The last %d bytes sent to %s may not have arrived: the connection couldn't be continued.", kept, plain.Text(k.s.Info.ClientName))})
			k.abort()
			return
		}
	}
}

func (k *keeper) nudgeNow() {
	select {
	case k.nudge <- struct{}{}:
	default:
	}
}

// awake is called when this computer slept: the websocket is checked at once.
func (k *keeper) awake(probe time.Duration) {
	k.mu.Lock()
	k.woke = true
	ws := k.ws
	k.mu.Unlock()
	select {
	case <-k.rs.Detached():
		k.nudgeNow()
	default:
		ws.probe(probe)
	}
}

// attachAgain tells whether an attempt that failed with e may work later: the network, the server restarting or
// being updated, the device reconnecting, a slot of the connection limit that frees when the old websocket closes, a
// sign-in refused once (a new token is taken).
func attachAgain(e *Error, unauthorized int) bool {
	switch e.Code {
	case CodeNetwork, "limit", "device_gone", "server_stopping":
		return true
	case "unauthorized":
		return unauthorized < 2
	}
	return Classify(e) == Passing
}

// endKind is how a stream ends after an attempt failed with e: a refusal of the server or the device is final; a
// device that no longer holds the stream, or a server that can't continue it, is a connection lost on its way, so
// that a shell or a copy is opened again (retry).
func endKind(e *Error, rs *session.Stream) Kind {
	switch e.Code {
	case session.CodeResumeClosed:
		if rs.Err() == nil {
			return Closed
		}
		return Passing
	case session.CodeResumeUnknown, session.CodeResumeStale, session.CodeResumeBad, codeResumeUnsupported:
		return Passing
	}
	if k := Classify(e); k == Passing {
		return k
	}
	return Final
}

func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Exit: ExitError, Code: CodeNetwork, Passing: true, Message: capital(err.Error()) + "."}
}

func seconds(d time.Duration) string {
	return strconv.Itoa(int(d.Round(time.Second)/time.Second)) + " s"
}

// resume is one attempt: /ws/resume, the server's checks, then a new TLS session with the device that continues the
// stream. A refusal inside TLS ends the stream (session.Stream.Reattach).
func (d *Device) resume(ctx context.Context, k *keeper) error {
	o, a := d.o, d.a
	q := url.Values{"client_id": {d.id}, "host": {o.host()}, "port": {strconv.Itoa(o.Port)}, "key": {d.keyFP},
		"scheme": {o.scheme()}, "resume_of": {k.resumeOf}}
	dialer, err := netcfg.Dialer() // the proxy settings are read again: the network may have changed
	if err != nil {
		return &Error{Exit: ExitError, Code: CodeNetwork, Message: err.Error()}
	}
	address := "ws" + strings.TrimPrefix(api.Root(a.Host), "http") + "/ws/resume?" + q.Encode()
	var ws *websocket.Conn
	res, err := request(ctx, a, func(h http.Header) (*http.Response, error) { // a sign-in of now, for each attempt
		var res *http.Response
		var err error
		ws, res, err = dialer.DialContext(ctx, address, h)
		if res == nil && err != nil {
			return nil, err
		}
		return res, nil
	})
	if err != nil {
		return networkError(a.Host, err)
	}
	name := plain.Text(k.s.Info.ClientName)
	if ws == nil {
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if res.Header.Get("Procy-Connect") == "" {
			if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
				return &Error{Exit: ExitError, Code: codeResumeUnsupported, Message: "The Procy server can't continue " +
					"connections now (it may have been changed back to an older version)."}
			}
			return foreign(a.Host, res.StatusCode)
		}
		return httpRefusal(a, res.StatusCode, b, false)
	}
	ws.SetReadLimit(1 << 20)
	c := newWSConn(ws)
	c.resumable(true)
	stop := context.AfterFunc(ctx, func() { _ = ws.NetConn().Close() })
	ans, err := c.readAnswer()
	stop()
	if err != nil {
		_ = c.Close()
		return networkError(a.Host, err)
	}
	if !ans.OK {
		_ = c.Close()
		return refusal(ans.Code, ans.Message, false)
	}
	switch {
	case ans.ClientID != d.id:
		_ = c.Close()
		e := otherDevice(d.id)
		e.Passing = true // a failed attempt, as another key
		return e
	case ans.Mode != "device" || ans.DeviceKey != k.peerKey:
		// Never anything but the key of the first connection, encrypted to the device.
		_ = c.Close()
		return keyUnproven("The server named another key for " + name + " than before. Nothing was sent to it.")
	case ans.Resume < session.ResumeVersion:
		_ = c.Close()
		return &Error{Exit: ExitError, Code: codeResumeUnsupported, Message: "The Procy server can't continue connections now."}
	}
	way, err := path(ans.Direct)
	if err == nil && way == session.PathDirect && ans.Direct == nil {
		err = noDirect(name, codeServerDirect)
	}
	if err != nil {
		_ = c.Close()
		return err
	}
	c.start()
	so := session.DialOptions{Key: d.key, PeerKey: k.peerKey, ALPN: session.ALPNPerson}
	d.directOptions(&so, way, ans.Direct)
	err = k.rs.Reattach(ctx, c, so)
	if err != nil {
		_ = c.Close()
		var nd *session.NoDirectError
		if errors.As(err, &nd) { // the network may allow it again in a moment
			e := noDirect(name, nd.Code)
			e.Passing = true
			return e
		}
		var wk *session.WrongKeyError
		if errors.As(err, &wk) {
			// Whatever answered didn't prove the key of the first connection. Nothing was sent to it; whoever relays
			// the attachment can present any key, so this is a failed attempt, not an end.
			return keyUnproven("What answered for " + name + " didn't prove the device's key, the one this connection " +
				"began with. Nothing was sent to it.")
		}
		var r *session.Refused
		if errors.As(err, &r) { // the device's refusal, inside TLS with the pinned key: the stream has ended
			return refusal(r.Code, r.Message, false)
		}
		if e := c.endErr(); e != nil {
			return e
		}
		return &Error{Exit: ExitError, Code: CodeNetwork, Passing: true, Message: "The encrypted connection to " + name +
			" didn't continue: " + err.Error()}
	}
	k.mu.Lock()
	k.ws = c
	k.mu.Unlock()
	return nil
}

// gate spreads the attempts of one device's streams: at most a few at once, and after a failure all of them wait
// (0.25 s doubling to 2 s, with jitter), so that a restarted server isn't met by every stream at the same moment.
type gate struct {
	slots chan struct{}

	mu        sync.Mutex
	failures  int
	notBefore time.Time
}

func newGate() *gate { return &gate{slots: make(chan struct{}, parallelTries)} }

// enter waits for the stream's turn; false when the deadline passed or the stream ended meanwhile.
func (g *gate) enter(k *keeper, deadline time.Time) bool {
	for {
		stop := k.stop
		if k.closing() {
			stop = nil // a stream that ended both directions finishes: Close waits for it
		}
		g.mu.Lock()
		wait := time.Until(g.notBefore)
		g.mu.Unlock()
		wait = max(wait, 0) + time.Duration(rand.Int64N(int64(tm().firstTry))) //nolint:gosec // jitter, not a secret
		if left := time.Until(deadline); wait > left {
			wait = left
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-k.nudge:
			t.Stop()
		case <-stop:
			t.Stop()
			if !k.s.gracefulEnd() {
				return false
			}
		case <-k.rs.Done():
			t.Stop()
			return false
		}
		if !time.Now().Before(deadline) {
			return false
		}
		g.mu.Lock()
		again := time.Now().Before(g.notBefore) // another stream failed meanwhile
		g.mu.Unlock()
		if again && !k.closing() {
			continue
		}
		select {
		case g.slots <- struct{}{}:
			return true
		case <-k.rs.Done():
			return false
		case <-time.After(time.Until(deadline)):
			return false
		}
	}
}

// leave ends an attempt: ok resets the waiting for all, failed makes all wait longer.
func (g *gate) leave(ok, failed bool) {
	<-g.slots
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case ok:
		g.failures, g.notBefore = 0, time.Time{}
	case failed:
		g.failures++
		base := min(tm().firstTry<<min(g.failures-1, 8), tm().maxTry)
		g.notBefore = time.Now().Add(base/2 + time.Duration(rand.Int64N(int64(base/2)+1))) //nolint:gosec // jitter
	}
}

// notes says what happens to a device's paused streams: nothing for a pause under 3 s, then one line, and one when
// they continued. Why one ended is said by whoever used it (Stream.End). The connections of a forward share them.
type notes struct {
	mu      sync.Mutex
	waiting map[*keeper]bool
	since   time.Time
	why     string
	said    bool
	timer   *time.Timer
}

func (d *Device) noteLine(line string) {
	w := d.o.Pauses
	if w == nil {
		w = d.o.Out
	}
	if w == nil || d.o.Quiet {
		return
	}
	writeNote(w, line)
}

func (n *notes) paused(k *keeper, why string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.waiting == nil {
		n.waiting = map[*keeper]bool{}
	}
	if len(n.waiting) == 0 {
		n.since, n.said, n.why = time.Now(), false, why
		d, name := k.d, plain.Text(k.s.Info.ClientName)
		n.timer = time.AfterFunc(tm().quietPause, func() {
			n.mu.Lock()
			if len(n.waiting) == 0 || n.said {
				n.mu.Unlock()
				return
			}
			n.said = true
			why := n.why
			n.mu.Unlock()
			d.noteLine(fmt.Sprintf("Connection to %s paused (%s); continuing…", name, why))
		})
	}
	n.waiting[k] = true
}

// over: k's pause is over; continued, or the stream ended.
func (n *notes) over(k *keeper, continued bool) {
	n.mu.Lock()
	if !n.waiting[k] {
		n.mu.Unlock()
		return
	}
	delete(n.waiting, k)
	if len(n.waiting) > 0 {
		n.mu.Unlock()
		return
	}
	n.timer.Stop()
	said, since := n.said, n.since
	n.said = false
	n.mu.Unlock()
	if said && continued {
		k.d.noteLine(fmt.Sprintf("Connection to %s continued after %s.", plain.Text(k.s.Info.ClientName), seconds(time.Since(since))))
	}
}

// WriteNote is writeNote, for the program's own last line about a connection that was open.
func WriteNote(w io.Writer, line string) { writeNote(w, line) }

// writeNote writes a line where a program may be using the terminal: in raw mode (an interactive ssh), a line ends
// with \r\n, and it starts on a line of its own.
func writeNote(w io.Writer, line string) {
	if f, ok := w.(interface{ Fd() uintptr }); ok && term.IsTerminal(int(f.Fd())) { //nolint:gosec // G115: a descriptor
		_, _ = io.WriteString(w, "\r\n"+line+"\r\n")
		return
	}
	_, _ = io.WriteString(w, line+"\n")
}
