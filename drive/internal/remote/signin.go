package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Kinds of drives.
const (
	KindSFTP = "sftp"
	KindSMB  = "smb"
)

// Target is what a drive shows, and how it signs in there.
type Target struct {
	Kind         string `json:"kind"`
	ClientID     string `json:"client_id"`
	Host         string `json:"host"` // "" is the device itself
	Port         int    `json:"port"` // 0 is the usual one
	CredentialID int64  `json:"credential_id"`
	KeyID        int64  `json:"key_id"`
	Username     string `json:"username"`
	Share        string `json:"share"`
	Path         string `json:"path"`
	ReadOnly     bool   `json:"read_only"`
	Computer     string `json:"computer"`
	MountedAs    string `json:"mounted_as"`
	App          string `json:"app"`
}

type driveOptions struct {
	Share     string `json:"share,omitempty"`
	Path      string `json:"path"`
	ReadOnly  bool   `json:"read_only"`
	Computer  string `json:"computer"`
	MountedAs string `json:"mounted_as"`
	App       string `json:"app"`
}

type openFrame struct {
	Type         string       `json:"type"`
	Kind         string       `json:"kind"`
	ClientID     string       `json:"client_id"`
	Host         string       `json:"host"`
	Port         int          `json:"port"`
	CredentialID int64        `json:"credential_id"`
	KeyID        int64        `json:"key_id"`
	Username     string       `json:"username"`
	Password     string       `json:"password"`
	Save         bool         `json:"save"`
	Drive        driveOptions `json:"drive"`
}

// serverFrame is any text frame of the server.
type serverFrame struct {
	Type   string `json:"type"`
	Stage  string `json:"stage"`
	Reason string `json:"reason"`

	Username string `json:"username"`
	CanSave  bool   `json:"can_save"`
	Said     string `json:"said"`
	KeyID    int64  `json:"key_id"`
	Notice   string `json:"notice"`

	Instruction string     `json:"instruction"`
	Prompts     []Question `json:"prompts"`
	Retry       bool       `json:"retry"`
	CanSkip     bool       `json:"can_skip"`
	Wrong       bool       `json:"wrong"`

	OldFingerprint string `json:"old_fingerprint"`
	NewFingerprint string `json:"new_fingerprint"`
	CanAccept      bool   `json:"can_accept"`

	Code    string `json:"code"`
	Message string `json:"message"`

	Drive *Info `json:"drive"`
}

// Why the server asks for a username and password.
const (
	AskNoneSaved   = "none_saved"
	AskRefused     = "refused"
	AskVaultLocked = "vault_locked"
)

// SignIn asks for a username and password.
type SignIn struct {
	Username string `json:"username"` // suggested
	Reason   string `json:"reason"`
	Said     string `json:"said"` // by the SSH or file server, when it refused
	Notice   string `json:"notice"`
	CanSave  bool   `json:"can_save"`
}

// Typed is the answer to a SignIn.
type Typed struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Save     bool   `json:"save"`
}

// Question is one of a Prompt.
type Question struct {
	Text string `json:"text"`
	Echo bool   `json:"echo"` // what is typed may be seen
}

// Prompt asks what the SSH server wants to know, such as a one-time code, or for the passphrase of a key.
type Prompt struct {
	Instruction string     `json:"instruction"`
	Questions   []Question `json:"questions"`
	Retry       bool       `json:"retry"`
	KeyID       int64      `json:"key_id"`
	CanSkip     bool       `json:"can_skip"` // another way to sign in may follow
	Wrong       bool       `json:"wrong"`
}

// HostKey asks whether a changed host key is right.
type HostKey struct {
	Old       string `json:"old"`
	New       string `json:"new"`
	CanAccept bool   `json:"can_accept"`
}

// Asker asks the person. An error ends the sign-in; ErrNobody means that nobody is there.
type Asker interface {
	SignIn(context.Context, SignIn) (Typed, error)
	// Prompt returns nil if the person skips it.
	Prompt(context.Context, Prompt) ([]string, error)
	HostKey(context.Context, HostKey) (bool, error)
	// Tell shows how far the sign-in is, or a notice.
	Tell(string)
}

// ErrNobody: the server wants to know something, and nobody is there to answer.
var ErrNobody = errors.New("nobody is there to sign in")

// ConnectError is why a drive can't be opened.
type ConnectError struct {
	Code    string
	Message string
	Stop    bool // trying again needs a person first
	Slow    bool // it may pass, but not soon
}

func (e *ConnectError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "The server answered " + Plain(e.Code) + "."
}

// Codes of a ConnectError that the server doesn't have.
const (
	CodeSignIn       = "sign_in_needed"
	CodeUnauthorized = "unauthorized" // the Procy server itself doesn't accept us
	CodeUpdate       = "update"
)

// Codes of a device that refuses connections made by the server ([connections] accept_from_server = false): a
// drive can't be opened there until its settings change.
const (
	CodeDeviceRefuses       = "device_refuses"
	CodeDeviceRefusesServer = "ERR_CODE_DEVICE_REFUSES_SERVER"
)

// refusedPrefix starts the device's own rejection of a channel it refuses; an older server passes it on as it is.
const refusedPrefix = "procy-refused:"

// ExitError is why the server ended a drive.
type ExitError struct{ Reason string }

func (e *ExitError) Error() string {
	switch e.Reason {
	case "disconnected":
		return "The drive was disconnected on the server."
	case "access_lost":
		return "You no longer have access to this device, or its saved sign-in was changed. Map the drive again."
	case "device_offline":
		return "The device went offline."
	case "server_stopping":
		return "The server is restarting."
	}
	return "The connection to the device broke."
}

// judge fills in what to do after an error of the server.
func judge(code, message string) *ConnectError {
	e := &ConnectError{Code: code, Message: Plain(message)}
	if strings.HasPrefix(e.Message, refusedPrefix) {
		e.Code, e.Message = CodeDeviceRefuses, "The device doesn't accept connections made by the Procy server (its [connections] accept_from_server setting)."
	}
	switch e.Code {
	case "sign_in_failed", "credential_not_found", "credential_wrong_address", "host_key_rejected", "insecure_server",
		"bad_request", CodeSignIn, CodeDeviceRefuses, CodeDeviceRefusesServer:
		e.Stop = true
	case "target_not_allowed", "share_not_found", "path_not_found", "drives_unavailable", AskVaultLocked:
		e.Slow = true
	}
	return e
}

// remembered is what a person typed and what worked, for the next connection. It is only kept in memory. One-time codes
// are never in it.
type remembered struct {
	username, password string
	// explicit sends them at once, in place of the saved sign-in: that one was refused, and trying it each time could lock
	// the account.
	explicit    bool
	passphrases map[int64]string
}

// dialer opens drives.
type dialer struct {
	check  func(*Info) error
	url    string
	header func(context.Context) (http.Header, error)
	target Target
	t      *times
	stats  *Stats
	client *websocket.Dialer

	known remembered
}

// open connects and signs in. asker may be nil.
func (d *dialer) open(ctx context.Context, asker Asker) (*conn, error) {
	header, err := d.header(ctx)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, d.t.dial)
	ws, res, err := d.client.DialContext(dialCtx, d.url, header)
	cancel()
	if err != nil {
		return nil, dialError(res, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = ws.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = ws.Close() })
	defer stop()
	ws.SetReadLimit(maxText)
	h := &handshake{d: d, ws: ws, asker: asker, frames: make(chan serverFrame), failed: make(chan error, 1), over: make(chan struct{})}
	defer close(h.over)
	info, err := h.run(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	ok = true
	return newConn(ws, *info, d.t, d.stats), nil
}

func dialError(res *http.Response, err error) error {
	if res == nil {
		return fmt.Errorf("the server can't be reached: %w", err)
	}
	if res.Body != nil {
		_ = res.Body.Close()
	}
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &ConnectError{Code: CodeUnauthorized, Message: "The server doesn't accept your sign-in any more. Run: procy login", Stop: true}
	case http.StatusLocked, http.StatusTooManyRequests:
		return &ConnectError{Code: "busy", Message: "The server refuses connections from here for a while, because of failed sign-ins.", Slow: true}
	case http.StatusNotFound:
		return &ConnectError{Code: "drives_unavailable", Message: "This server has no drives yet. It has to be updated.", Slow: true}
	}
	return fmt.Errorf("the server answered with status %d", res.StatusCode)
}

type handshake struct {
	d      *dialer
	ws     *websocket.Conn
	asker  Asker
	frames chan serverFrame
	failed chan error
	over   chan struct{}

	typed       Typed
	explicit    bool
	passphrases map[int64]string
}

// read passes on one frame at a time. It stops after the last one of the sign-in, so that what follows is left to conn.
func (h *handshake) read() {
	for {
		kind, b, err := h.ws.ReadMessage()
		if err != nil {
			h.failed <- fmt.Errorf("the connection broke during the sign-in: %w", err)
			return
		}
		var f serverFrame
		if kind != websocket.TextMessage || json.Unmarshal(b, &f) != nil {
			h.failed <- errProtocol
			return
		}
		select {
		case h.frames <- f:
		case <-h.over:
			return
		}
		if f.Type == "ready" || f.Type == "error" || f.Type == "exit" {
			return
		}
	}
}

func (h *handshake) send(v any) error {
	_ = h.ws.SetWriteDeadline(time.Now().Add(h.d.t.dial))
	if err := h.ws.WriteJSON(v); err != nil {
		return fmt.Errorf("the connection broke during the sign-in: %w", err)
	}
	return nil
}

func (h *handshake) next(wait time.Duration) (*serverFrame, error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case f := <-h.frames:
		return &f, nil
	case err := <-h.failed:
		return nil, err
	case <-t.C:
		return nil, errors.New("the server didn't answer during the sign-in")
	}
}

// ask runs a question while it watches the connection: the server doesn't wait forever.
func (h *handshake) ask(ctx context.Context, do func(context.Context) (any, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type reply struct {
		v   any
		err error
	}
	done := make(chan reply, 1)
	go func() {
		v, err := do(ctx)
		done <- reply{v, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return r.err
		}
		return h.send(r.v)
	case err := <-h.failed:
		cancel()
		<-done
		return err
	case f := <-h.frames: // the server gave up
		cancel()
		<-done
		if f.Type == "error" {
			return judge(f.Code, f.Message)
		}
		return errProtocol
	}
}

// maxQuestions is how often a server may ask before it is taken to be broken.
const maxQuestions = 50

func (h *handshake) run(ctx context.Context) (*Info, error) {
	d := h.d
	// A slow reply to a ping wouldn't matter here: nothing large is on the line.
	go h.read()
	t := d.target
	open := openFrame{
		Type: "open", Kind: t.Kind, ClientID: t.ClientID, Host: t.Host, Port: t.Port, CredentialID: t.CredentialID, KeyID: t.KeyID,
		Username: t.Username,
		Drive:    driveOptions{Share: t.Share, Path: t.Path, ReadOnly: t.ReadOnly, Computer: t.Computer, MountedAs: t.MountedAs, App: t.App},
	}
	if d.known.password != "" && d.known.explicit {
		open.Username, open.Password, open.CredentialID, open.KeyID = d.known.username, d.known.password, 0, 0
		h.typed, h.explicit = Typed{Username: d.known.username, Password: d.known.password}, true
	}
	if err := h.send(open); err != nil {
		return nil, err
	}
	h.passphrases = map[int64]string{}
	replayed := map[int64]bool{}
	for asked := 0; ; {
		f, err := h.next(d.t.answer)
		if err != nil {
			return nil, err
		}
		if asked++; asked > maxQuestions {
			return nil, errProtocol
		}
		switch f.Type {
		case "status":
			switch f.Stage {
			case "connecting":
				h.tell("Connecting to the device…")
			case "signing_in":
				h.tell("Signing in…")
			}
			continue
		case "ready":
			if f.Drive == nil {
				return nil, &ConnectError{Code: "drives_unavailable", Message: "This server has no drives yet. It has to be updated.", Slow: true}
			}
			if err := f.Drive.check(); err != nil {
				return nil, err
			}
			f.Drive.Account = f.Username
			if d.check != nil {
				if err := d.check(f.Drive); err != nil {
					return nil, err
				}
			}
			h.tell(f.Notice)
			h.remember()
			return f.Drive, nil
		case "error":
			if f.Code == "sign_in_failed" {
				d.known = remembered{}
			}
			return nil, judge(f.Code, f.Message)
		case "exit":
			return nil, &ExitError{Reason: f.Reason}
		case "auth_required":
			if k := &d.known; k.password != "" && !k.explicit && f.Reason != AskRefused && h.typed.Password == "" {
				h.typed = Typed{Username: k.username, Password: k.password}
				err = h.send(map[string]any{"type": "auth", "username": k.username, "password": k.password})
				break
			}
			d.known.password = ""
			h.explicit = h.explicit || f.Reason == AskRefused && h.typed.Password == ""
			err = h.askSignIn(ctx, f)
		case "prompt":
			if p, ok := d.known.passphrases[f.KeyID]; ok && f.KeyID != 0 && !f.Wrong && !replayed[f.KeyID] && len(f.Prompts) == 1 {
				replayed[f.KeyID] = true
				h.passphrases[f.KeyID] = p
				err = h.send(map[string]any{"type": "answers", "answers": []string{p}})
				break
			}
			err = h.askPrompt(ctx, f)
		case "host_key_changed":
			err = h.askHostKey(ctx, f)
		default:
			continue // what newer servers may say
		}
		if err != nil {
			return nil, err
		}
	}
}

func (h *handshake) tell(s string) {
	if h.asker != nil && s != "" {
		h.asker.Tell(Plain(s))
	}
}

// remember keeps what has just worked.
func (h *handshake) remember() {
	k := &h.d.known
	k.username, k.password, k.explicit = h.typed.Username, h.typed.Password, h.explicit
	if h.typed.Save { // the server has it now
		k.username, k.password = "", ""
	}
	if len(h.passphrases) > 0 {
		k.passphrases = h.passphrases
	}
}

func nobody(code, message string) error { return judge(code, message) }

func (h *handshake) askSignIn(ctx context.Context, f *serverFrame) error {
	if h.asker == nil {
		if f.Reason == AskVaultLocked {
			return nobody(AskVaultLocked, "The vault with the saved sign-in is locked. Unlock it on the Procy website.")
		}
		return nobody(CodeSignIn, "The drive needs you to sign in again.")
	}
	q := SignIn{Username: Plain(f.Username), Reason: f.Reason, Said: Plain(f.Said), Notice: Plain(f.Notice), CanSave: f.CanSave}
	return h.ask(ctx, func(ctx context.Context) (any, error) {
		typed, err := h.asker.SignIn(ctx, q)
		if err != nil {
			return nil, err
		}
		if typed.Username == "" {
			typed.Username = f.Username
		}
		h.typed = typed
		return map[string]any{"type": "auth", "username": typed.Username, "password": typed.Password, "save": typed.Save}, nil
	})
}

func (h *handshake) askPrompt(ctx context.Context, f *serverFrame) error {
	if h.asker == nil {
		return nobody(CodeSignIn, "The drive needs you to sign in again.")
	}
	if len(f.Prompts) > 20 {
		return errProtocol
	}
	q := Prompt{Instruction: Plain(f.Instruction), Retry: f.Retry, KeyID: f.KeyID, CanSkip: f.CanSkip, Wrong: f.Wrong}
	for _, p := range f.Prompts {
		q.Questions = append(q.Questions, Question{Text: Plain(p.Text), Echo: p.Echo})
	}
	return h.ask(ctx, func(ctx context.Context) (any, error) {
		answers, err := h.asker.Prompt(ctx, q)
		if err != nil {
			return nil, err
		}
		if answers == nil && q.CanSkip {
			delete(h.passphrases, q.KeyID)
			return map[string]any{"type": "answers", "skip": true}, nil
		}
		if len(answers) != len(q.Questions) {
			return nil, io.ErrUnexpectedEOF
		}
		if q.KeyID != 0 && len(answers) == 1 {
			h.passphrases[q.KeyID] = answers[0]
		}
		if answers == nil {
			answers = []string{}
		}
		return map[string]any{"type": "answers", "answers": answers}, nil
	})
}

func (h *handshake) askHostKey(ctx context.Context, f *serverFrame) error {
	if h.asker == nil {
		return nobody("host_key_rejected", "The device shows another host key than before. Mount the drive again to check it.")
	}
	q := HostKey{Old: Plain(f.OldFingerprint), New: Plain(f.NewFingerprint), CanAccept: f.CanAccept}
	return h.ask(ctx, func(ctx context.Context) (any, error) {
		ok, err := h.asker.HostKey(ctx, q)
		if err != nil {
			return nil, err
		}
		if !ok || !q.CanAccept {
			return nil, judge("host_key_rejected", "The host key wasn't accepted, so the drive isn't opened.")
		}
		return map[string]string{"type": "accept_host_key", "fingerprint": f.NewFingerprint}, nil
	})
}
