// Package remote talks to a Procy server: it opens a drive, with the sign-in to the device or file server, and sends its
// requests. It connects again by itself when the connection breaks.
package remote

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Types of binary frames. Each is a type, the id of a request and a payload.
const (
	frameMessage = 1 // a request, or its answer (JSON)
	frameData    = 2
	frameEnd     = 3 // of the data of a put
	frameCredit  = 4
	frameCancel  = 5
	headerBytes  = 5
)

const protocol = 1

// What a server may tell us to use. Values outside are cut, so that a hostile one can't make us use much memory.
const (
	maxData      = 1 << 20
	maxWindow    = 16 << 20
	maxRequests  = 256
	maxText      = 64 << 10
	maxListBytes = 64 << 20 // of one folder: about half a million files
	maxPath      = 4 << 10
)

// Entry is a file or a folder on the device.
type Entry struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime"` // in nanoseconds
	Dir      bool   `json:"dir"`
	ReadOnly bool   `json:"read_only"`
}

// Expect says what a file has to be for a request to go on. Nil is anything.
type Expect struct {
	Absent bool
	Size   int64
	MTime  int64
}

// MarshalJSON writes it as the server wants it.
func (e Expect) MarshalJSON() ([]byte, error) {
	if e.Absent {
		return []byte(`{"absent":true}`), nil
	}
	return fmt.Appendf(nil, `{"size":%d,"mtime":%d}`, e.Size, e.MTime), nil
}

// Expected returns what a request expects if the file is to be as e.
func (e *Entry) Expected() *Expect { return &Expect{Size: e.Size, MTime: e.MTime} }

// SameTime tells whether a storage made got of the time that was sent. Many only keep seconds, FAT every second one.
func SameTime(sent, got int64) bool {
	if sent == got {
		return true
	}
	for _, step := range []time.Duration{100, time.Microsecond, time.Millisecond, time.Second, 2 * time.Second} {
		if sent-sent%int64(step) == got {
			return true
		}
	}
	return false
}

type request struct {
	Op      string  `json:"op"`
	Path    string  `json:"path"`
	To      string  `json:"to,omitempty"`
	Replace bool    `json:"replace,omitempty"`
	Offset  int64   `json:"offset,omitempty"`
	Length  int64   `json:"length,omitempty"`
	Size    int64   `json:"size,omitempty"`
	MTime   int64   `json:"mtime,omitempty"`
	Expect  *Expect `json:"expect,omitempty"`
}

type answer struct {
	Entry *Entry `json:"entry"`
	Total int64  `json:"total"`
	Free  int64  `json:"free"`
	Error *Error `json:"error"`
}

// Codes of the server's answers to a request.
const (
	CodeNotFound    = "not_found"
	CodeExists      = "exists"
	CodeChanged     = "changed"
	CodeDenied      = "denied"
	CodeReadOnly    = "read_only"
	CodeNotEmpty    = "not_empty"
	CodeIsDir       = "is_dir"
	CodeNotDir      = "not_dir"
	CodeInUse       = "in_use"
	CodeNoSpace     = "no_space"
	CodeBadName     = "bad_name"
	CodeBadRequest  = "bad_request"
	CodeCanceled    = "canceled"
	CodeUnsupported = "unsupported"
	CodeFailed      = "failed"
	CodeIncomplete  = "incomplete"
)

// Error is a server's answer that a request failed.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Message != "" {
		return Plain(e.Message)
	}
	return "the server answered " + Plain(e.Code)
}

// Code returns the code of an Error, or "".
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

var (
	// ErrOffline: the drive isn't connected, and wasn't for longer than a program should wait.
	ErrOffline = errors.New("the drive isn't connected")
	// ErrLost: the connection broke before the answer came, so nobody knows whether the request was done.
	ErrLost = errors.New("the connection broke before the server answered")
	// ErrTimeout: the server is there, but didn't answer this request.
	ErrTimeout = errors.New("the server didn't answer in time")

	errProtocol = errors.New("the server sent something that isn't allowed")
)

func putHeader(b []byte, kind byte, id uint32) {
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], id)
}

func frame(kind byte, id uint32, payload []byte) []byte {
	b := make([]byte, headerBytes, headerBytes+len(payload))
	putHeader(b, kind, id)
	return append(b, payload...)
}

func creditFrame(id uint32, n int64) []byte {
	return frame(frameCredit, id, binary.BigEndian.AppendUint32(nil, uint32(n))) //nolint:gosec // G115: at most maxWindow
}

// parseEntries reads a part of a folder. Names that could lead out of the folder are left out: the device may be hostile.
func parseEntries(b []byte) ([]Entry, error) {
	var all []Entry
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, errProtocol
	}
	good := all[:0]
	for _, e := range all {
		if GoodName(e.Name) && e.Size >= 0 {
			good = append(good, e)
		}
	}
	return good, nil
}

// GoodName tells whether a file may have this name at all.
func GoodName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 1024 && !strings.ContainsAny(name, "/\x00") &&
		utf8.ValidString(name) && !strings.ContainsRune(name, utf8.RuneError)
}

func checkPath(p string) error {
	if p == "" {
		return nil
	}
	if len(p) > maxPath {
		return &Error{Code: CodeBadName, Message: "The path is too long."}
	}
	for part := range strings.SplitSeq(p, "/") {
		if !GoodName(part) {
			return &Error{Code: CodeBadName, Message: "The device can't have a file with this name."}
		}
	}
	return nil
}

// Plain makes a text of the server fit for a terminal: without control characters, and not too long.
func Plain(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case r < 0x20, r >= 0x7f && r < 0xa0, r == 0x2028, r == 0x2029, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	if r := []rune(s); len(r) > 1000 {
		s = string(r[:1000]) + "…"
	}
	return strings.TrimSpace(s)
}
