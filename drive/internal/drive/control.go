//go:build linux || windows

package drive

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Status is how a mounted drive is.
type Status struct {
	State        remote.Phase    `json:"state"`
	Mounted      bool            `json:"mounted"`
	Ended        bool            `json:"ended,omitempty"` // it was unmounted with the tools of the system, and still saves
	ReadOnly     bool            `json:"read_only"`
	Encrypted    bool            `json:"encrypted"`
	Error        string          `json:"error,omitempty"`
	Note         string          `json:"note,omitempty"` // how it is while connected, such as shared storage that is full
	UnsavedFiles int             `json:"unsaved_files"`
	UnsavedBytes int64           `json:"unsaved_bytes"`
	Pending      []cache.Pending `json:"pending,omitempty"` // the first of them
	Others       []AccountLeft   `json:"other_accounts,omitempty"`
	PID          int             `json:"pid"`
}

// What a command asks.
const (
	askStatus  = "status"
	askAttach  = "attach" // to sign in, and wait until the drive is mounted
	askUnmount = "unmount"
)

type request struct {
	Ask string `json:"ask"`
	Now bool   `json:"now,omitempty"` // unmount: don't wait for saves
}

// message goes both ways on the socket, one JSON value each.
type message struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Code string `json:"code,omitempty"` // of a failure that the server refused

	SignIn  *remote.SignIn  `json:"sign_in,omitempty"`
	Prompt  *remote.Prompt  `json:"prompt,omitempty"`
	HostKey *remote.HostKey `json:"host_key,omitempty"`
	Status  *Status         `json:"status,omitempty"`

	// The answers.
	Typed   *remote.Typed `json:"typed,omitempty"`
	Answers []string      `json:"answers,omitempty"`
	Skip    bool          `json:"skip,omitempty"`
	OK      bool          `json:"ok,omitempty"`
	Stop    bool          `json:"stop,omitempty"` // nobody answers
}

const (
	typeTell   = "tell"
	typeAsk    = "ask"
	typeAnswer = "answer"
	typeStatus = "status"
	typeDone   = "done"
	typeFailed = "failed"
)

// line is a connection between a command and a drive.
type line struct {
	c   net.Conn
	dec *json.Decoder
	mu  sync.Mutex
	enc *json.Encoder
}

func newLine(c net.Conn) *line { return &line{c: c, dec: json.NewDecoder(c), enc: json.NewEncoder(c)} }

func (l *line) send(v any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return l.enc.Encode(v)
}

func dial(key string) (*line, error) {
	dir, err := Dir(key)
	if err != nil {
		return nil, err
	}
	c, err := net.DialTimeout("unix", socketPath(dir), 5*time.Second)
	if err != nil {
		return nil, err
	}
	return newLine(c), nil
}

// Ask returns the status of a drive.
func Ask(key string) (*Status, error) {
	l, err := dial(key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.c.Close() }()
	_ = l.c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := l.send(request{Ask: askStatus}); err != nil {
		return nil, err
	}
	var m message
	if err := l.dec.Decode(&m); err != nil {
		return nil, err
	}
	if m.Status == nil {
		return nil, errors.New("the drive didn't answer")
	}
	return m.Status, nil
}

// Attach has asker answer the questions of a drive until it is mounted and connected.
func Attach(ctx context.Context, key string, asker remote.Asker) error {
	var l *line
	var err error
	for begin := time.Now(); ; time.Sleep(50 * time.Millisecond) { // it may only be starting
		if l, err = dial(key); err == nil || time.Since(begin) > 10*time.Second || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return errors.New("the drive's program doesn't answer")
	}
	defer func() { _ = l.c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = l.c.Close() })
	defer stop()
	if err := l.send(request{Ask: askAttach}); err != nil {
		return err
	}
	for {
		var m message
		if err := l.dec.Decode(&m); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("the drive's program ended unexpectedly")
		}
		switch m.Type {
		case typeTell:
			asker.Tell(m.Text)
		case typeDone:
			return nil
		case typeFailed:
			return m.failure()
		case typeAsk:
			a, err := answer(ctx, asker, &m)
			if err != nil {
				_ = l.send(message{Type: typeAnswer, Stop: true})
				return err
			}
			if err := l.send(a); err != nil {
				return err
			}
		}
	}
}

// failed is the message for a failure: with the code of the server's refusal, for the command to tell.
func failed(err error) message {
	m := message{Type: typeFailed, Text: err.Error()}
	var refused *remote.ConnectError
	if errors.As(err, &refused) {
		m.Code = refused.Code
	}
	return m
}

// failure is the error of a failed message.
func (m *message) failure() error {
	if m.Code != "" {
		return &remote.ConnectError{Code: m.Code, Message: m.Text}
	}
	return errors.New(m.Text)
}

func answer(ctx context.Context, asker remote.Asker, m *message) (*message, error) {
	a := &message{Type: typeAnswer}
	switch {
	case m.SignIn != nil:
		typed, err := asker.SignIn(ctx, *m.SignIn)
		a.Typed = &typed
		return a, err
	case m.Prompt != nil:
		answers, err := asker.Prompt(ctx, *m.Prompt)
		a.Answers, a.Skip = answers, answers == nil
		return a, err
	case m.HostKey != nil:
		ok, err := asker.HostKey(ctx, *m.HostKey)
		a.OK = ok
		return a, err
	}
	return a, nil
}

// ErrNoAnswer is Unmount's answer when the drive's program says nothing for long: it is stuck, and the command doesn't
// wait for it forever.
var ErrNoAnswer = errors.New("the drive's program doesn't answer")

// unmountSilence is how long Unmount waits for a word of the drive's program: while it saves it tells how much is left
// every 700ms, and an unmount takes some seconds at most.
var unmountSilence = 2 * time.Minute

// Unmount ends a drive. Unless now is set it first waits for all to be saved; tell hears how much is left.
func Unmount(ctx context.Context, key string, now bool, tell func(*Status)) error {
	l, err := dial(key)
	if err != nil {
		return errors.New("the drive's program doesn't answer")
	}
	defer func() { _ = l.c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = l.c.Close() })
	defer stop()
	if err := l.send(request{Ask: askUnmount, Now: now}); err != nil {
		return err
	}
	for {
		var m message
		_ = l.c.SetReadDeadline(time.Now().Add(unmountSilence))
		if err := l.dec.Decode(&m); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return ErrNoAnswer
			}
			return nil // it ended, as it should
		}
		switch m.Type {
		case typeStatus:
			tell(m.Status)
		case typeDone:
			return nil
		case typeFailed:
			return m.failure()
		}
	}
}

// relay is an Asker that asks the attached command.
type relay struct {
	l   *line
	in  chan *message
	end chan struct{} // closed when the command is gone
}

func (r *relay) ask(ctx context.Context, m *message) (*message, error) {
	m.Type = typeAsk
	if r.l.send(m) != nil {
		return nil, remote.ErrNobody
	}
	select {
	case a := <-r.in:
		if a.Stop {
			return nil, remote.ErrNobody
		}
		return a, nil
	case <-r.end:
		return nil, remote.ErrNobody
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *relay) SignIn(ctx context.Context, q remote.SignIn) (remote.Typed, error) {
	a, err := r.ask(ctx, &message{SignIn: &q})
	if err != nil {
		return remote.Typed{}, err
	}
	if a.Typed == nil {
		return remote.Typed{}, remote.ErrNobody
	}
	return *a.Typed, nil
}

func (r *relay) Prompt(ctx context.Context, q remote.Prompt) ([]string, error) {
	a, err := r.ask(ctx, &message{Prompt: &q})
	if err != nil || a.Skip {
		return nil, err
	}
	if a.Answers == nil {
		a.Answers = []string{}
	}
	return a.Answers, nil
}

func (r *relay) HostKey(ctx context.Context, q remote.HostKey) (bool, error) {
	a, err := r.ask(ctx, &message{HostKey: &q})
	if err != nil {
		return false, err
	}
	return a.OK, nil
}

func (r *relay) Tell(s string) { _ = r.l.send(message{Type: typeTell, Text: s}) }
