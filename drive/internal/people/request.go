package people

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/netcfg"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// The kinds of sign-in of a request.
const (
	None   = ""
	Basic  = "basic"
	Bearer = "bearer"
)

// Request is one to the server's API.
type Request struct {
	Method, Host, Path string // Path is below /api/v1
	Kind, Secret       string
	Body               any // sent as JSON if not nil
	IPv4               bool
	Tries              int       // of a GET; 0: PROCY_CURL_TRIES, else 4
	Notice             io.Writer // where it says that it tries again
}

// Answer is what the server said.
type Answer struct {
	Status int
	Body   []byte // without newlines at the end
}

// OK tells whether the status is 2xx.
func (a *Answer) OK() bool { return a.Status >= 200 && a.Status < 300 }

// NetError is a request without a complete answer. Code is the exit status that curl has for it.
type NetError struct {
	Code int
	Err  error
}

func (e *NetError) Error() string {
	var setting *netcfg.SettingError
	if errors.As(e.Err, &setting) {
		return setting.Error() // this computer's, so the person can do something about it
	}
	return fmt.Sprintf("curl error %d", e.Code)
}
func (e *NetError) Unwrap() error { return e.Err }

// Passing tells whether another try may help (not e.g. with 60, a certificate that isn't trusted).
func (e *NetError) Passing() bool {
	switch e.Code {
	case 5, 6, 7, 16, 18, 28, 35, 52, 55, 56, 92:
		return true
	}
	return false
}

// PassingStatus tells whether an HTTP status is a passing failure of the server. 401, 403, 423 and 429 never are: the
// server counts failed attempts and bans the address.
func PassingStatus(status int) bool {
	switch status {
	case 408, 500, 502, 503, 504:
		return true
	}
	return false
}

const (
	maxSeconds = 20 * time.Second // no new try of a GET starts after it
	maxTries   = 4
	maxBody    = 64 << 20
)

func envTries() int { return int(Uint(os.Getenv("PROCY_CURL_TRIES"), maxTries, 1, maxTries)) }

// Notice tells the person something while a command goes on.
func Notice(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, "procy: "+format+"\n", args...)
	}
}

// Do sends the request. A GET that fails in passing is repeated, and says so; other methods are sent once, as the
// server may have done what they ask although its answer got lost. The error is a *NetError or that of ctx.
func (r Request) Do(ctx context.Context) (*Answer, error) {
	tries := 1
	if r.Method == http.MethodGet {
		if tries = r.Tries; tries == 0 {
			tries = envTries()
		}
	}
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = json.Marshal(r.Body); err != nil {
			return nil, err
		}
	}
	started := time.Now()
	for try := 1; ; try++ {
		a, err := r.once(ctx, body, max(maxSeconds-time.Since(started), 3*time.Second))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var why string
		var ne *NetError
		switch {
		case errors.As(err, &ne) && ne.Passing():
			why = fmt.Sprintf("no answer from %s (%v)", r.Host, ne)
		case err != nil:
			return nil, err
		case PassingStatus(a.Status):
			why = fmt.Sprintf("%s answered HTTP %d", r.Host, a.Status)
		default:
			return a, nil
		}
		if try >= tries || time.Since(started) >= maxSeconds {
			return a, err
		}
		Notice(r.Notice, "%s; trying again (%d of %d)...", why, try+1, tries)
		if err := RetryPause(ctx, try); err != nil {
			return nil, err
		}
	}
}

// RetryPause waits before try+1: 0.5, 1, 2, 4 s and up to half of that more at random.
func RetryPause(ctx context.Context, try int) error {
	ms := 500 << (try - 1)
	var b [2]byte
	_, _ = rand.Read(b[:])
	ms += int(binary.LittleEndian.Uint16(b[:])) % (ms / 2)
	return Pause(ctx, time.Duration(ms)*time.Millisecond)
}

// header is what authorizes the request.
func (r Request) header() string {
	switch r.Kind {
	case Basic:
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(r.Secret))
	case Bearer:
		return "Bearer " + r.Secret
	}
	return ""
}

// send is one try over the network. It gives up when nothing arrives for 12 s, as a long answer over a slow connection
// may take its time; other methods than GET have 60 s in all.
func (r Request) send(ctx context.Context, body []byte, left time.Duration) (*Answer, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := min(left, 12*time.Second)
	if r.Method != http.MethodGet {
		idle = time.Minute
	}
	timedOut := false
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()
	fail := func(err error, reading bool) error {
		if !timer.Stop() {
			timedOut = true
		}
		return &NetError{Code: curlCode(err, timedOut, reading), Err: err}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, api.Root(r.Host)+r.Path, reader)
	if err != nil {
		return nil, &NetError{Code: 3, Err: err}
	}
	req.Header.Set("User-Agent", "procy-cli")
	if h := r.header(); h != "" {
		req.Header.Set("Authorization", h)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client, err := netcfg.Client()
	if r.IPv4 {
		client, err = netcfg.ClientIPv4()
	}
	if err != nil {
		return nil, &NetError{Code: 77, Err: err} // PROCY_CA_FILE
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fail(err, false)
	}
	defer func() { _ = res.Body.Close() }()
	var all bytes.Buffer
	part := make([]byte, 32<<10)
	for {
		n, err := res.Body.Read(part)
		all.Write(part[:n])
		if all.Len() > maxBody {
			return nil, &NetError{Code: 63, Err: errors.New("the answer is too long")}
		}
		if err == io.EOF {
			return &Answer{Status: res.StatusCode, Body: bytes.TrimRight(all.Bytes(), "\n")}, nil
		}
		if err != nil {
			return nil, fail(err, true)
		}
		if r.Method == http.MethodGet && n > 0 {
			timer.Reset(idle)
		}
	}
}

// curlCode is the exit status that curl has for an error.
func curlCode(err error, timedOut, reading bool) int {
	var dns *net.DNSError
	var cert *netcfg.CertError
	var proxy *netcfg.ProxyError
	var socks *netcfg.SocksError
	var setting *netcfg.SettingError
	var verify *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	var op *net.OpError
	var ne net.Error
	switch {
	case timedOut:
		return 28
	case errors.As(err, &cert), errors.As(err, &verify), errors.As(err, &unknown):
		return 60
	case errors.As(err, &setting):
		return 97
	case errors.As(err, &socks):
		if socks.Reply == 2 { // not allowed
			return 97
		}
		return 7
	case errors.As(err, &proxy):
		return 97 // a proxy that refuses won't change its mind
	case errors.As(err, &record), errors.As(err, &alert):
		return 35
	case errors.As(err, &dns):
		return 6
	case errors.As(err, &ne) && ne.Timeout():
		return 28
	case errors.As(err, &op) && op.Op == "dial", errors.Is(err, syscall.ECONNREFUSED):
		return 7
	case reading && errors.Is(err, io.ErrUnexpectedEOF):
		return 18
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return 52
	}
	return 56
}

func firstError(v any) any {
	if list, ok := Field(v, "errors").([]any); ok && len(list) > 0 {
		return list[0]
	}
	return nil
}

// ErrorText is the message of an API error: {"errors":[{"code","title","detail"}]} or the older {"error":{"text"}};
// else all of the answer.
func (a *Answer) ErrorText() string {
	v, err := ParseJSON(a.Body)
	if err != nil {
		return Printable(string(a.Body))
	}
	for _, x := range []any{Field(firstError(v), "title", "detail", "code"), Field(Field(v, "error"), "text"), Field(v, "error")} {
		if x != nil {
			return Printable(Raw(x))
		}
	}
	return Printable(Raw(v))
}

// ErrorCode is the error code of the answer, such as authorization_pending, or "".
func (a *Answer) ErrorCode() string {
	v, err := ParseJSON(a.Body)
	if err != nil {
		return ""
	}
	for _, x := range []any{Field(firstError(v), "code"), Field(Field(v, "error"), "code"), Field(v, "error")} {
		if x != nil {
			return Raw(x)
		}
	}
	return ""
}

// RouteMissing tells whether the server doesn't have the route (an older one). The API's own errors, such as a 404 for
// an unknown client, have "errors"; the 404 for an unknown route has not. A server with CORS settings answers 405.
func (a *Answer) RouteMissing() bool {
	if a.Status == 405 {
		return true
	}
	var v struct {
		Errors []json.RawMessage `json:"errors"`
	}
	return a.Status == 404 && (json.Unmarshal(a.Body, &v) != nil || v.Errors == nil)
}

// Object is the answer, which has to be a JSON object.
func (a *Answer) Object() (*Object, error) {
	v, err := ParseJSON(a.Body)
	if err != nil {
		return nil, err
	}
	o, ok := v.(*Object)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return o, nil
}

// Data decodes the "data" of the answer.
func (a *Answer) Data(out any) error {
	var v struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(a.Body, &v); err != nil {
		return err
	}
	if len(v.Data) == 0 {
		return nil
	}
	return json.Unmarshal(v.Data, out)
}

// Banned is the error for 429, too many requests, and 423, too many failed sign-ins from this address.
func Banned(status int) error {
	return Failf("Rate limited / temporarily banned (HTTP %d). Wait before retrying.", status)
}

// CantReach is the error for a request without an answer. What a person can do about a proxy or a certificate is said
// too.
func CantReach(host string, err error) error {
	return NoAnswer(fmt.Sprintf("Cannot reach %s (%v).", host, err), err)
}

// NoAnswer is CantReach with another message.
func NoAnswer(message string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var cert *netcfg.CertError
	var proxy *netcfg.ProxyError
	var socks *netcfg.SocksError
	var ne *NetError
	passing := errors.As(err, &ne) && ne.Passing()
	if errors.As(err, &cert) {
		message += "\n" + plain.Text(cert.Error())
	} else if errors.As(err, &proxy) {
		message += "\n" + plain.Text(proxy.Error())
	} else if errors.As(err, &socks) {
		message += "\n" + plain.Text(socks.Error())
	}
	if errors.As(err, &cert) || errors.As(err, &proxy) || errors.As(err, &socks) {
		passing = false
	}
	return &Fail{Status: 1, Message: message, Passing: passing}
}

// Quote is a word for a shell, as bash's printf %q writes it.
func Quote(s string) string {
	if s == "" {
		return "''"
	}
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("%+-./:=@_", r), r >= 0x80:
		case r == '~' || r == '#':
			if i == 0 || r == '~' && (s[i-1] == ':' || s[i-1] == '=') {
				b.WriteByte('\\')
			}
		default:
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
