package connect

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// Times of the websocket, as I-3 has them; a resumable stream's are shorter, so that a dead path is seen well within
// the device's hold time. Tests shorten them.
var (
	pingEvery = 30 * time.Second
	silence   = 75 * time.Second
)

const maxFrame = 32 << 10 // of the bytes procy sends; the server sends at most 64 KiB

// answer is the server's first frame.
type answer struct {
	Type         string `json:"type"`
	V            int    `json:"v"`
	OK           bool   `json:"ok"`
	Code         string `json:"code"`
	Message      string `json:"message"`
	Mode         string `json:"mode"`
	ClientID     string `json:"client_id"`
	ClientName   string `json:"client_name"`
	User         string `json:"user"`
	DeviceKey    string `json:"device_key"`
	Reason       string `json:"reason"`
	ConnectionID string `json:"connection_id"`
	// HalfClose (mode server): the server passes procy's eof on to the device and relays until the device's end.
	// A server before it leaves it out.
	HalfClose bool `json:"half_close"`
	// Resume (mode device): the version of resuming that the server routes for this connection; 0 or left out: none.
	Resume int `json:"resume"`
	// ResumeOf, of /ws/resume: the stream's first connection.
	ResumeOf string `json:"resume_of"`
	// Direct is left out by a server that can't introduce direct connections.
	Direct *Direct `json:"direct"`
}

// wsConn carries the bytes of a connection in binary frames, and its end and the server's messages in text frames.
type wsConn struct {
	ws      *websocket.Conn
	writing sync.Mutex
	data    chan []byte
	rest    []byte
	stop    chan struct{}
	once    sync.Once

	pingEvery, silence time.Duration

	mu       sync.Mutex
	err      error // why reading ended: io.EOF, an *Error of an end frame, or the network's
	ended    *Error
	paused   string // the code of the server's last pause frame
	closed   bool
	wroteEOF bool
	writes   atomic.Int64 // messages written: ABORT, the last one of a stream, is seen to have gone out
}

func newWSConn(ws *websocket.Conn) *wsConn {
	c := &wsConn{ws: ws, data: make(chan []byte, 16), stop: make(chan struct{}), pingEvery: pingEvery, silence: silence}
	alive := func() { _ = ws.SetReadDeadline(time.Now().Add(c.silenceNow())) }
	ws.SetPongHandler(func(string) error { alive(); return nil })
	ws.SetPingHandler(func(m string) error {
		alive()
		err := ws.WriteControl(websocket.PongMessage, []byte(m), time.Now().Add(10*time.Second))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil
		}
		return err
	})
	return c
}

// resumable gives the websocket the times of a resumable stream (on), or the usual ones.
func (c *wsConn) resumable(on bool) {
	c.mu.Lock()
	if on {
		c.pingEvery, c.silence = tm().ping, tm().silence
	} else {
		c.pingEvery, c.silence = pingEvery, silence
	}
	c.mu.Unlock()
}

func (c *wsConn) silenceNow() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.silence
}

// probe pings at once and takes the websocket for dead unless a frame comes within d: after this computer slept, as
// the timers of the websocket didn't count the sleep.
func (c *wsConn) probe(d time.Duration) {
	_ = c.ws.SetReadDeadline(time.Now().Add(d))
	_ = c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(d))
}

// pauseCode is the code of the server's last pause frame, or "".
func (c *wsConn) pauseCode() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// readAnswer reads the first frame.
func (c *wsConn) readAnswer() (*answer, error) {
	_ = c.ws.SetReadDeadline(time.Now().Add(c.silenceNow()))
	kind, b, err := c.ws.ReadMessage()
	if err != nil {
		return nil, err
	}
	var a answer
	if kind != websocket.TextMessage || json.Unmarshal(b, &a) != nil || a.Type != "answer" {
		return nil, errors.New("the server's first message isn't an answer")
	}
	return &a, nil
}

// start reads the frames after the answer, and pings.
func (c *wsConn) start() {
	go c.read()
	go c.ping()
}

func (c *wsConn) ping() {
	for {
		c.mu.Lock()
		every := c.pingEvery
		c.mu.Unlock()
		t := time.NewTimer(every)
		select {
		case <-t.C:
			if c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)) != nil {
				return
			}
		case <-c.stop:
			t.Stop()
			return
		}
	}
}

func (c *wsConn) read() {
	var why error
	defer func() {
		c.mu.Lock()
		if c.err == nil {
			c.err = why
		}
		c.mu.Unlock()
		close(c.data)
	}()
	for {
		_ = c.ws.SetReadDeadline(time.Now().Add(c.silenceNow()))
		kind, b, err := c.ws.ReadMessage()
		if err != nil {
			why = err
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed {
				why = net.ErrClosed
			} else if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				why = io.EOF
			}
			return
		}
		if kind == websocket.BinaryMessage {
			if len(b) == 0 {
				continue
			}
			select {
			case c.data <- b:
			case <-c.stop:
				why = net.ErrClosed
				return
			}
			continue
		}
		var m struct{ Type, Code, Message string }
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		switch m.Type {
		case "eof":
			why = io.EOF
			// Frames may still come: an end. Wait for it, without bytes.
			c.mu.Lock()
			c.err = io.EOF
			c.mu.Unlock()
			go c.drain()
			return
		case "end":
			e := endError(m.Code, m.Message)
			c.mu.Lock()
			c.ended = e
			c.mu.Unlock()
			why = e
			return
		case "pause": // only on a resumable connection: the server closes it next; the stream goes on elsewhere
			c.mu.Lock()
			c.paused = plain.Text(m.Code)
			c.mu.Unlock()
		}
	}
}

// drain reads after the server's eof, for an end or the close.
func (c *wsConn) drain() {
	for {
		_ = c.ws.SetReadDeadline(time.Now().Add(c.silenceNow()))
		kind, b, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		var m struct{ Type, Code, Message string }
		if kind == websocket.TextMessage && json.Unmarshal(b, &m) == nil && m.Type == "end" {
			c.mu.Lock()
			c.ended = endError(m.Code, m.Message)
			c.mu.Unlock()
			return
		}
	}
}

func (c *wsConn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		b, ok := <-c.data
		if !ok {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.err == nil {
				return 0, io.EOF
			}
			return 0, c.err
		}
		c.rest = b
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.writing.Lock()
	defer c.writing.Unlock()
	if e := c.endErr(); e != nil {
		return 0, e
	}
	if c.wroteEOF {
		return 0, errors.New("the connection's writing has ended")
	}
	n := 0
	for len(p) > 0 {
		part := p[:min(len(p), maxFrame)]
		if err := c.ws.WriteMessage(websocket.BinaryMessage, part); err != nil {
			if e := c.endErr(); e != nil {
				return n, e
			}
			return n, err
		}
		n += len(part)
		p = p[len(part):]
		c.writes.Add(1)
	}
	return n, nil
}

// CloseWrite tells the server that no more bytes come from here.
func (c *wsConn) CloseWrite() error {
	c.writing.Lock()
	defer c.writing.Unlock()
	if c.wroteEOF {
		return nil
	}
	c.wroteEOF = true
	return c.ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"eof"}`))
}

// isClosed says if nothing more can be written: closed here, or broken.
func (c *wsConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed || c.err != nil && !errors.Is(c.err, io.EOF)
}

func (c *wsConn) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		close(c.stop)
		c.writing.Lock()
		_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(time.Second))
		c.writing.Unlock()
		_ = c.ws.Close()
	})
	return nil
}

// readErr is why reading the websocket ended, or nil while it goes on.
func (c *wsConn) readErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// endErr returns the end the server sent, or nil.
func (c *wsConn) endErr() *Error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ended
}
