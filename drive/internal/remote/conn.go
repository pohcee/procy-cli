package remote

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Info is what the server says of an open drive.
type Info struct {
	Account       string `json:"-"` // that signed in to the device
	ID            string `json:"id"`
	Protocol      int    `json:"protocol"`
	ReadOnly      bool   `json:"read_only"`
	Encrypted     bool   `json:"encrypted"` // the way between the server and the storage
	CaseSensitive bool   `json:"case_sensitive"`
	ReadWindow    int64  `json:"read_window"`
	WriteStart    int64  `json:"write_start"`
	MaxData       int64  `json:"max_data"`
	MaxRequests   int    `json:"max_requests"`
}

func (i *Info) check() error {
	if i.Protocol != protocol {
		return &ConnectError{Code: "update", Message: "The server speaks another version of drives. Update procy-drive.", Stop: true}
	}
	if i.ReadWindow <= 0 || i.WriteStart <= 0 || i.MaxData <= 0 || i.MaxRequests < 4 {
		return errProtocol
	}
	i.ReadWindow = min(i.ReadWindow, maxWindow)
	i.WriteStart = min(i.WriteStart, maxWindow)
	i.MaxData = min(i.MaxData, maxData)
	i.MaxRequests = min(i.MaxRequests, maxRequests)
	return nil
}

// Times, which tests shorten.
type times struct {
	silence   time.Duration // without any frame: the connection is dead
	quiet     time.Duration // without any frame while something is asked: ask for a sign of life
	dead      time.Duration // and then wait so long for it
	write     time.Duration // for one frame
	small     time.Duration // for an answer to a small request
	progress  time.Duration // for a part of a file, or the end of a save; the server waits 3 minutes for a storage
	abandoned time.Duration // for the answer to a canceled request
	offline   time.Duration // how long a request waits for a new connection
	firstWait time.Duration // before the second try to connect
	lastWait  time.Duration
	slowWait  time.Duration // after a refusal that may pass
	dial      time.Duration
	answer    time.Duration // of the server during the sign-in
}

var defaultTimes = times{
	silence: 65 * time.Second, quiet: 10 * time.Second, dead: 20 * time.Second, write: 90 * time.Second,
	small: 60 * time.Second, progress: 200 * time.Second, abandoned: 30 * time.Second, offline: 10 * time.Second,
	firstWait: 500 * time.Millisecond, lastWait: time.Minute, slowWait: 5 * time.Minute,
	dial: 30 * time.Second, answer: 3 * time.Minute,
}

// conn is one websocket with an open drive. It ends for good with the first error.
type conn struct {
	ws   *websocket.Conn
	info Info
	t    *times

	writing sync.Mutex
	last    atomic.Int64 // when something came
	stats   *Stats

	slots map[class]chan struct{}

	mu    sync.Mutex
	calls map[uint32]*call
	id    uint32
	err   error
	done  chan struct{}
}

// class is a kind of request. Each has a share of what may be under way, so that large files don't keep a folder from
// opening.
type class int

const (
	small class = iota
	reads
	puts
	all
)

func newConn(ws *websocket.Conn, info Info, t *times, stats *Stats) *conn {
	n := info.MaxRequests
	c := &conn{ws: ws, info: info, t: t, stats: stats, calls: map[uint32]*call{}, done: make(chan struct{}), slots: map[class]chan struct{}{
		small: make(chan struct{}, n),
		reads: make(chan struct{}, max(1, n/2)),
		puts:  make(chan struct{}, max(1, n/4)),
		all:   make(chan struct{}, n),
	}}
	c.seen()
	return c
}

func (c *conn) seen() { c.last.Store(time.Now().UnixNano()) }

func (c *conn) silentFor() time.Duration { return time.Duration(time.Now().UnixNano() - c.last.Load()) }

// end closes the connection. What waits for an answer gets ErrLost.
func (c *conn) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	close(c.done)
	_ = c.ws.Close()
}

func (c *conn) cause() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *conn) write(kind int, b []byte) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(c.t.write))
	if err := c.ws.WriteMessage(kind, b); err != nil {
		c.end(fmt.Errorf("%w: %w", ErrLost, err))
		return ErrLost
	}
	return nil
}

func (c *conn) writeText(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.write(websocket.TextMessage, b)
}

// run reads frames until the connection ends, and returns why it did.
func (c *conn) run() error {
	go c.watch()
	c.ws.SetReadLimit(max(maxText, c.info.MaxData+headerBytes))
	pongs := make(chan string, 1)
	go func() {
		for {
			select {
			case p := <-pongs:
				c.writing.Lock()
				// Not the library's own pong: that one gives up when a large frame is on a slow line.
				_ = c.ws.WriteControl(websocket.PongMessage, []byte(p), time.Now().Add(c.t.write))
				c.writing.Unlock()
			case <-c.done:
				return
			}
		}
	}()
	c.ws.SetPingHandler(func(p string) error {
		c.seen()
		_ = c.ws.SetReadDeadline(time.Now().Add(c.t.silence))
		select {
		case pongs <- p:
		default:
		}
		return nil
	})
	for {
		_ = c.ws.SetReadDeadline(time.Now().Add(c.t.silence))
		kind, b, err := c.ws.ReadMessage()
		if err != nil {
			c.end(fmt.Errorf("%w: %w", ErrLost, err))
			return c.cause()
		}
		c.seen()
		if kind == websocket.TextMessage {
			err = c.text(b)
		} else {
			err = c.take(b)
		}
		if err != nil {
			c.end(err)
			return c.cause()
		}
	}
}

// watch notices a connection that is dead without saying so, long before TCP does.
func (c *conn) watch() {
	t := time.NewTicker(max(c.t.quiet/4, time.Millisecond))
	defer t.Stop()
	var asked time.Time
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		c.mu.Lock()
		waiting := len(c.calls) > 0
		c.mu.Unlock()
		silent := c.silentFor()
		switch {
		case !waiting || silent < c.t.quiet:
			asked = time.Time{}
		case asked.IsZero():
			asked = time.Now()
			go func() { _ = c.writeText(map[string]string{"type": "ping"}) }()
		case time.Since(asked) > c.t.dead:
			c.end(fmt.Errorf("%w: nothing came for %s", ErrLost, silent.Round(time.Second)))
			return
		}
	}
}

func (c *conn) text(b []byte) error {
	var f serverFrame
	if json.Unmarshal(b, &f) != nil {
		return errProtocol
	}
	switch f.Type {
	case "exit":
		return &ExitError{Reason: f.Reason}
	case "error":
		return &ConnectError{Code: f.Code, Message: Plain(f.Message)}
	}
	return nil // pong, and what newer servers may say
}

// take hands a binary frame to its request.
func (c *conn) take(b []byte) error {
	if len(b) < headerBytes {
		return errProtocol
	}
	kind, id, payload := b[0], binary.BigEndian.Uint32(b[1:]), b[headerBytes:]
	c.mu.Lock()
	a := c.calls[id]
	if a != nil && kind == frameMessage {
		delete(c.calls, id)
	}
	c.mu.Unlock()
	if a == nil {
		return nil // answered or given up meanwhile
	}
	switch kind {
	case frameMessage:
		var res answer
		if json.Unmarshal(payload, &res) != nil {
			return errProtocol
		}
		a.finish(&res)
		c.release(a.class)
	case frameData:
		if int64(len(payload)) > c.info.MaxData || !a.data(payload) {
			return errProtocol
		}
	case frameCredit:
		if len(payload) != 4 {
			return errProtocol
		}
		a.grant(int64(binary.BigEndian.Uint32(payload)))
	default:
		return errProtocol
	}
	return nil
}

func (c *conn) acquire(ctx context.Context, k class) error {
	for _, slot := range []chan struct{}{c.slots[k], c.slots[all]} {
		select {
		case slot <- struct{}{}:
		case <-ctx.Done():
			if slot == c.slots[all] {
				<-c.slots[k]
			}
			return ctx.Err()
		case <-c.done:
			return ErrLost
		}
	}
	return nil
}

func (c *conn) release(k class) {
	<-c.slots[all]
	<-c.slots[k]
}

// call is a request that isn't answered yet.
type call struct {
	c     *conn
	id    uint32
	class class
	wake  chan struct{}

	mu      sync.Mutex
	answer  *answer
	queue   [][]byte
	allowed int64 // data the server may still send
	credit  int64 // data we may still send
	dropped bool  // nobody waits for it any more
}

// start sends a request.
func (c *conn) start(ctx context.Context, k class, r *request) (*call, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if err := c.acquire(ctx, k); err != nil {
		return nil, err
	}
	a := &call{c: c, class: k, wake: make(chan struct{}, 1)}
	switch r.Op {
	case "read":
		a.allowed = c.info.ReadWindow
	case "list":
		a.allowed = maxListBytes
	case "put":
		a.credit = c.info.WriteStart
	}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return nil, ErrLost
	}
	c.id++
	for c.calls[c.id] != nil {
		c.id++
	}
	a.id = c.id
	c.calls[a.id] = a
	c.mu.Unlock()
	if err := c.write(websocket.BinaryMessage, frame(frameMessage, a.id, b)); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *call) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *call) finish(res *answer) {
	a.mu.Lock()
	a.answer = res
	a.mu.Unlock()
	a.signal()
}

// data keeps a part that came. It is false if the server sent more than it may.
func (a *call) data(b []byte) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.allowed -= int64(len(b))
	if a.allowed < 0 {
		return false
	}
	if !a.dropped {
		a.queue = append(a.queue, b)
		a.signal()
	}
	return true
}

func (a *call) grant(n int64) {
	a.mu.Lock()
	a.credit = min(a.credit+n, 1<<40)
	a.mu.Unlock()
	a.signal()
}

// cancel tells the server that nobody wants the answer any more. The request counts until the answer is there; if it
// doesn't come, the connection isn't worth keeping.
func (a *call) cancel() {
	a.mu.Lock()
	a.dropped, a.queue = true, nil
	done := a.answer != nil
	a.mu.Unlock()
	if done {
		return
	}
	go func() {
		if a.c.write(websocket.BinaryMessage, frame(frameCancel, a.id, nil)) != nil {
			return
		}
		t := time.NewTimer(a.c.t.abandoned)
		defer t.Stop()
		for {
			select {
			case <-a.wake:
				a.mu.Lock()
				done := a.answer != nil
				a.mu.Unlock()
				if done {
					return
				}
			case <-a.c.done:
				return
			case <-t.C:
				a.c.end(fmt.Errorf("%w: a request was never answered", ErrLost))
				return
			}
		}
	}()
}

// next waits for data or the answer. After a cancel of ctx or a timeout the request is given up.
func (a *call) next(ctx context.Context, wait time.Duration) ([]byte, *answer, error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		a.mu.Lock()
		if len(a.queue) > 0 {
			b := a.queue[0]
			a.queue[0], a.queue = nil, a.queue[1:]
			a.mu.Unlock()
			return b, nil, nil
		}
		res := a.answer
		a.mu.Unlock()
		if res != nil {
			return nil, res, nil
		}
		select {
		case <-a.wake:
		case <-ctx.Done():
			a.cancel()
			return nil, nil, ctx.Err()
		case <-a.c.done:
			// The answer may have come just before.
			a.mu.Lock()
			res := a.answer
			some := len(a.queue) > 0
			a.mu.Unlock()
			if res != nil || some {
				continue
			}
			return nil, nil, ErrLost
		case <-t.C:
			a.cancel()
			return nil, nil, ErrTimeout
		}
	}
}

// do sends a small request and waits for its answer.
func (c *conn) do(ctx context.Context, r *request) (*answer, error) {
	a, err := c.start(ctx, small, r)
	if err != nil {
		return nil, err
	}
	b, res, err := a.next(ctx, c.t.small)
	switch {
	case err != nil:
		return nil, err
	case b != nil:
		c.end(errProtocol)
		return nil, ErrLost
	case res.Error != nil:
		return nil, res.Error
	}
	return res, nil
}

func (c *conn) list(ctx context.Context, path string) ([]Entry, error) {
	a, err := c.start(ctx, small, &request{Op: "list", Path: path})
	if err != nil {
		return nil, err
	}
	var entries []Entry
	for {
		b, res, err := a.next(ctx, c.t.small)
		switch {
		case err != nil:
			return nil, err
		case b != nil:
			part, err := parseEntries(b)
			if err != nil {
				c.end(err)
				return nil, ErrLost
			}
			entries = append(entries, part...)
			continue
		case res.Error != nil:
			return nil, res.Error
		}
		return entries, nil
	}
}

// read passes a part of a file to each, and returns how much that was, also with an error.
func (c *conn) read(ctx context.Context, path string, off, length int64, expect *Expect, each func([]byte) error) (n int64, _ *Entry, _ error) {
	a, err := c.start(ctx, reads, &request{Op: "read", Path: path, Offset: off, Length: length, Expect: expect})
	if err != nil {
		return 0, nil, err
	}
	var owed int64
	for {
		b, res, err := a.next(ctx, c.t.progress)
		switch {
		case err != nil:
			return n, nil, err
		case b != nil:
			if length > 0 && n+int64(len(b)) > length {
				c.end(errProtocol)
				return n, nil, ErrLost
			}
			if err := each(b); err != nil {
				a.cancel()
				return n, nil, err
			}
			n += int64(len(b))
			c.stats.Read.Add(int64(len(b)))
			if owed += int64(len(b)); owed >= c.info.ReadWindow/4 {
				a.mu.Lock()
				a.allowed += owed
				a.mu.Unlock()
				if err := c.write(websocket.BinaryMessage, creditFrame(a.id, owed)); err != nil {
					return n, nil, err
				}
				owed = 0
			}
			continue
		case res.Error != nil:
			return n, nil, res.Error
		case res.Entry == nil:
			c.end(errProtocol)
			return n, nil, ErrLost
		}
		return n, res.Entry, nil
	}
}

// errSource is a failure to read what is to be saved.
type errSource struct{ error }

func (e errSource) Unwrap() error { return e.error }

// put sends a file. An ErrLost or ErrTimeout, or the end of ctx, leaves open whether it was saved.
func (c *conn) put(ctx context.Context, r *request, from io.ReaderAt) (*Entry, error) {
	a, err := c.start(ctx, puts, r)
	if err != nil {
		return nil, err
	}
	err = a.send(ctx, r.Size, from)
	if err != nil {
		// The server's answer says what became of the file, so it is worth a moment.
		if !errors.Is(err, ErrLost) {
			if c.write(websocket.BinaryMessage, frame(frameCancel, a.id, nil)) != nil {
				return nil, ErrLost
			}
		}
	}
	wait, waitCtx := c.t.progress, ctx
	if err != nil {
		wait, waitCtx = c.t.abandoned, context.WithoutCancel(ctx)
	}
	res, err2 := a.result(waitCtx, wait)
	if err2 != nil && waitCtx.Err() != nil {
		if c.write(websocket.BinaryMessage, frame(frameCancel, a.id, nil)) != nil {
			return nil, ErrLost
		}
		res, err2 = a.result(context.WithoutCancel(ctx), c.t.abandoned)
	}
	switch {
	case err2 != nil:
		a.cancel()
		return nil, err2
	case res.Error != nil && res.Error.Code == CodeCanceled && err != nil:
		return nil, err
	case res.Error != nil && res.Error.Code == CodeCanceled && ctx.Err() != nil:
		return nil, ctx.Err()
	case res.Error != nil:
		return nil, res.Error
	case res.Entry == nil:
		c.end(errProtocol)
		return nil, ErrLost
	}
	return res.Entry, nil
}

// result waits for the answer of a put without giving it up.
func (a *call) result(ctx context.Context, wait time.Duration) (*answer, error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		a.mu.Lock()
		res := a.answer
		a.mu.Unlock()
		if res != nil {
			return res, nil
		}
		select {
		case <-a.wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-a.c.done:
			a.mu.Lock()
			res := a.answer
			a.mu.Unlock()
			if res != nil {
				return res, nil
			}
			return nil, ErrLost
		case <-t.C:
			return nil, ErrTimeout
		}
	}
}

// send sends the data of a put as the server has room for it. It returns nil if the server answered before the end.
func (a *call) send(ctx context.Context, size int64, from io.ReaderAt) error {
	buf := make([]byte, headerBytes+min(a.c.info.MaxData, max(size, 1)))
	putHeader(buf, frameData, a.id)
	for off := int64(0); off < size; {
		n, err := a.room(ctx, min(size-off, int64(len(buf)-headerBytes)))
		if err != nil || n == 0 {
			return err
		}
		if _, err := io.ReadFull(io.NewSectionReader(from, off, n), buf[headerBytes:headerBytes+n]); err != nil {
			return errSource{err}
		}
		if err := a.c.write(websocket.BinaryMessage, buf[:headerBytes+n]); err != nil {
			return err
		}
		a.c.stats.Written.Add(n)
		off += n
	}
	return a.c.write(websocket.BinaryMessage, frame(frameEnd, a.id, nil))
}

// room waits until something may be sent, and returns how much. 0: the server has answered already.
func (a *call) room(ctx context.Context, want int64) (int64, error) {
	t := time.NewTimer(a.c.t.progress)
	defer t.Stop()
	for {
		a.mu.Lock()
		if a.answer != nil {
			a.mu.Unlock()
			return 0, nil
		}
		// The server ends a drive that has too many small frames waiting, so this waits for a whole one, or the rest. All
		// credit comes back in the end, which is at least what there was at the start.
		if n := min(want, a.credit); n == want || n >= a.c.info.WriteStart {
			a.credit -= n
			a.mu.Unlock()
			return n, nil
		}
		a.mu.Unlock()
		select {
		case <-a.wake:
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-a.c.done:
			return 0, ErrLost
		case <-t.C:
			return 0, ErrTimeout
		}
	}
}

// Stats count the contents of files that passed.
type Stats struct{ Read, Written atomic.Int64 }
