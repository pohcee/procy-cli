// Package connect opens a connection to a service on a device through the Procy server, signed in as a person: one
// websocket per connection, with TLS 1.3 from this computer to an updated device inside it. It follows the ladder of
// the protocol: a refusal is final, an old server is the caller's to handle (a port tunnel, never end to end), and a
// connection that wouldn't be encrypted to the device is never opened when end to end was asked.
package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pohcee/procy-server/share/session"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/netcfg"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// Options of a connection.
type Options struct {
	Device   string // a name or an id
	Host     string // on the device's side; "" is 127.0.0.1
	Port     int
	Scheme   string // for Tunnel Activity: ssh, rdp, scp, rsync, sshfs or forward; "" is forward
	EndToEnd bool   // only encrypted to the device; also PROCY_END_TO_END=1
	Out      io.Writer
	// Quiet leaves out the line about the connection, but never that it isn't encrypted to the device; and the lines
	// about pauses of resumable connections.
	Quiet bool
	// Pauses gets the lines about pauses of resumable connections; nil: Out.
	Pauses io.Writer
}

// Info is what the server says about the device and the connection.
type Info struct {
	Version    int    `json:"version"`
	ClientID   string `json:"client_id"`
	ClientName string `json:"client_name"`
	User       string `json:"user"`
	// Encrypted: of a preflight, that the device can be reached encrypted to itself; of a connection, that it is.
	Encrypted bool   `json:"encrypted"`
	DeviceKey string `json:"device_key"`
	Online    bool   `json:"online"`
	// Reason says why it isn't encrypted to the device: device_old, device_key_missing, node_old (of a connection
	// also no_person_key). A server before it says none in the preflight.
	Reason string `json:"reason,omitempty"`
	// Direct is nil of a server that can't introduce direct connections.
	Direct *Direct `json:"direct,omitempty"`
	// Of a connection only.
	// Path is how its bytes go (session.PathRelay or PathDirect), and NoDirect why not directly, if that was tried.
	Path     string `json:"-"`
	NoDirect string `json:"-"`
	// Of a connection only.
	ConnectionID string `json:"-"`
	Plain        bool   `json:"-"` // the server is reached without TLS (http://)
}

// endToEnd tells whether o asks for it, or the environment does. A direct connection is always encrypted to the device.
func (o Options) endToEnd() bool { return o.EndToEnd || EnvEndToEnd() || mustDirect() }

// EnvEndToEnd tells whether PROCY_END_TO_END (legacy name: RPORT_END_TO_END) asks for connections encrypted to the
// device only. procy_end_to_end of the Bash commands (test/bash/procy-utils.sh) read them the same way.
func EnvEndToEnd() bool {
	v := strings.ToLower(strings.TrimSpace(auth.Env("END_TO_END")))
	return v != "" && v != "0" && v != "false" && v != "no"
}

func (o Options) host() string {
	if o.Host == "" {
		return "127.0.0.1"
	}
	return o.Host
}

func (o Options) scheme() string {
	if o.Scheme == "" {
		return "forward"
	}
	return o.Scheme
}

// Target is what the person asked for, inside the session: host:port as given.
func (o Options) Target() string { return net.JoinHostPort(o.host(), strconv.Itoa(o.Port)) }

// ParseTarget reads [HOST:]PORT, with an IPv6 address in brackets.
func ParseTarget(s string) (host string, port int, err error) {
	p := s
	if strings.Contains(s, ":") {
		if host, p, err = net.SplitHostPort(s); err != nil || host == "" {
			return "", 0, fmt.Errorf("%q isn't a port or HOST:PORT", s)
		}
	}
	port, err = strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("%q isn't a port or HOST:PORT", s)
	}
	return host, port, nil
}

// Device is a device, as a connection needs it: resolved and checked once, for any number of connections.
type Device struct {
	a     *auth.Auth
	o     Options
	id    string
	info  Info // of the preflight
	key   session.Key
	keyFP string
	seen  seen // when it was last reached, or online
	// Of resumable streams: their attempts to attach again, and what is said of their pauses.
	gate  *gate
	notes notes
}

// Check asks the server whether the person may connect to the device (the preflight); it touches no device. With
// end to end, a device that can't be encrypted to is an Error with ExitNotE2E, and the Info is still returned.
func Check(ctx context.Context, a *auth.Auth, o Options) (Info, error) {
	id, err := resolve(ctx, a, o)
	if err != nil {
		return Info{}, err
	}
	info, err := preflight(ctx, a, o, id)
	if err != nil {
		return info, err
	}
	if err := mustBeDirect(info); err != nil {
		return info, err
	}
	if o.endToEnd() && !info.Encrypted {
		return info, NotEncrypted(info)
	}
	return info, nil
}

// mustBeDirect refuses a connection that has to be direct and can't, as far as the server knows.
func mustBeDirect(i Info) error {
	way, err := path(i.Direct)
	switch {
	case err != nil:
		return err
	case way != session.PathDirect:
	case i.Direct == nil:
		return noDirect(i.ClientName, codeServerDirect)
	case !i.Encrypted && i.Reason == "node_old":
		return NotEncrypted(i) // the server is being updated: try again
	case !i.Encrypted:
		return noDirect(i.ClientName, session.CodeDirectUnsupported)
	}
	return nil
}

// NotEncrypted is the refusal, with end to end, of a connection that the preflight says wouldn't be encrypted to the
// device: nothing was opened. During a rolling update the node holding the device may be too old (reason node_old):
// then the server is being updated, and the device's client isn't to blame.
func NotEncrypted(i Info) *Error {
	name := plain.Text(i.ClientName)
	switch i.Reason {
	case "node_old":
		return &Error{Exit: ExitNotE2E, Code: "node_updating", Message: said["node_updating"]}
	case "device_key_missing":
		return &Error{Exit: ExitNotE2E, Code: "device_old", Message: "The connection to " + name +
			" can't be encrypted to it: its Procy client has no device key. Nothing was opened."}
	}
	return &Error{Exit: ExitNotE2E, Code: "device_old", Message: "The connection to " + name +
		" can't be encrypted to it: its Procy client has to be updated. Nothing was opened."}
}

// Prepare checks the device once, and loads the person's key, for Open.
func Prepare(ctx context.Context, a *auth.Auth, o Options) (*Device, error) {
	id, err := resolve(ctx, a, o)
	if err != nil {
		return nil, err
	}
	info, err := preflight(ctx, a, o, id)
	if err != nil {
		return nil, err
	}
	key, fp, err := personKey()
	if err != nil {
		return nil, &Error{Exit: ExitError, Code: "person_key", Message: err.Error()}
	}
	if err := mustBeDirect(info); err != nil {
		return nil, err
	}
	d := &Device{a: a, o: o, id: id, info: info, key: key, keyFP: fp, gate: newGate()}
	if info.Online {
		d.seen.mark()
	}
	return d, nil
}

// Info is what the preflight said.
func (d *Device) Info() Info { return d.info }

// Open opens one connection: the preflight, then the websocket.
func Open(ctx context.Context, a *auth.Auth, o Options) (net.Conn, Info, error) {
	d, err := Prepare(ctx, a, o)
	if err != nil {
		return nil, Info{}, err
	}
	s, err := d.Open(ctx)
	if err != nil {
		return nil, d.info, err
	}
	return s, s.Info, nil
}

// FindDevice finds a device by its name or id, and says which organization has it if it isn't this one.
func FindDevice(ctx context.Context, au *auth.Auth, s *api.Server, name string) (*api.Device, error) {
	found, err := s.Devices(ctx, name)
	if err != nil {
		return nil, err
	}
	switch len(found) {
	case 1:
		return &found[0], nil
	case 0:
	default:
		ids := []string{}
		for _, d := range found {
			ids = append(ids, d.ID)
		}
		return nil, fmt.Errorf("several devices are named %q. Use the id of one: %s", name, strings.Join(ids, ", "))
	}
	others, names := au.OtherOrgs(ctx)
	for i, other := range others {
		s, err := other.Server(ctx)
		if err != nil {
			continue
		}
		if found, err := s.Devices(ctx, name); err == nil && len(found) > 0 {
			return nil, fmt.Errorf("%q is in your organization %q: add --org %q", name, names[i], names[i])
		}
	}
	return nil, fmt.Errorf("there is no device %q", name)
}

// Resolve finds the id of the device of o, as Open does.
func Resolve(ctx context.Context, a *auth.Auth, o Options) (string, error) { return resolve(ctx, a, o) }

// resolve finds the id of the device.
func resolve(ctx context.Context, a *auth.Auth, o Options) (string, error) {
	if o.Port < 1 || o.Port > 65535 {
		return "", &Error{Exit: ExitError, Code: "bad_request", Message: "The port has to be from 1 to 65535."}
	}
	for {
		s, err := a.Server(ctx)
		if err != nil {
			return "", signInError(err, false)
		}
		d, err := FindDevice(ctx, a, s, o.Device)
		if api.Status(err) == http.StatusUnauthorized {
			if a.Refused() {
				continue
			}
			return "", &Error{Exit: ExitRefused, Code: "unauthorized", Message: capital(a.Why().Error()) + "."}
		}
		if err != nil {
			if status := api.Status(err); status != 0 {
				return "", &Error{Exit: ExitError, Code: CodeNetwork, Message: capital(err.Error()) + ".", Passing: passingStatus(status)}
			}
			var pe *netcfg.ProxyError
			var ce *netcfg.CertError
			if errors.As(err, &pe) || errors.As(err, &ce) {
				return "", &Error{Exit: ExitError, Code: CodeNetwork, Message: capital(err.Error())}
			}
			if strings.HasPrefix(err.Error(), "can't reach") {
				return "", &Error{Exit: ExitError, Code: CodeNetwork, Message: capital(err.Error()), Passing: true}
			}
			return "", &Error{Exit: ExitRefused, Code: "no_access", Message: capital(err.Error()) + "."}
		}
		return d.ID, nil
	}
}

// signInError is an error of the sign-in's header: a session that is over or unreadable, or another server's, is
// unauthorized; the server or the network failing while a token of the organization is made isn't.
func signInError(err error, refused bool) *Error {
	status := api.Status(err)
	var pe *netcfg.ProxyError
	var ce *netcfg.CertError
	switch {
	case errors.Is(err, auth.ErrSignedOut), status == http.StatusUnauthorized:
	case errors.As(err, &pe), errors.As(err, &ce):
		return &Error{Exit: ExitError, Code: CodeNetwork, Message: capital(err.Error())}
	case passingStatus(status), status == 0 && strings.Contains(err.Error(), "can't reach"):
		return &Error{Exit: ExitError, Code: CodeNetwork, Message: capital(err.Error()) + ".", Passing: true}
	}
	exit := ExitRefused
	if !refused {
		exit = ExitError
	}
	return &Error{Exit: exit, Code: "unauthorized", Message: capital(err.Error()) + "."}
}

// passingStatus tells whether an HTTP status of the server may pass: it is restarting, or too busy for a moment.
func passingStatus(status int) bool {
	return status == http.StatusRequestTimeout || status >= 500 && status != http.StatusNotImplemented
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// request sends a GET with the sign-in, again once with a new token if the old one was refused.
func request(ctx context.Context, a *auth.Auth, do func(http.Header) (*http.Response, error)) (*http.Response, error) {
	for again := true; ; again = false {
		h, err := a.Header(ctx)
		if err != nil {
			return nil, signInError(err, true)
		}
		h.Set("User-Agent", "procy-cli")
		res, err := do(h)
		if err != nil || res == nil || res.StatusCode != http.StatusUnauthorized || !again ||
			res.Header.Get("Procy-Connect") == "" || !a.Refused() {
			return res, err
		}
		_ = res.Body.Close()
	}
}

func preflight(ctx context.Context, a *auth.Auth, o Options, id string) (Info, error) {
	q := url.Values{"client_id": {id}, "port": {strconv.Itoa(o.Port)}}
	if o.Host != "" {
		q.Set("host", o.Host)
	}
	client, err := netcfg.Client()
	if err != nil {
		return Info{}, &Error{Exit: ExitError, Code: CodeNetwork, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := request(ctx, a, func(h http.Header) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.Root(a.Host)+"/connect?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header = h
		return client.Do(req)
	})
	if err != nil {
		return Info{}, networkError(a.Host, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.Header.Get("Procy-Connect") == "" {
		if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
			return Info{}, oldServer(o.endToEnd(), o.Device)
		}
		return Info{}, foreign(a.Host, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return Info{}, httpRefusal(a, res.StatusCode, b, o.endToEnd())
	}
	var out struct {
		Data Info `json:"data"`
	}
	if json.Unmarshal(b, &out) != nil || out.Data.ClientID == "" {
		return Info{}, &Error{Exit: ExitError, Code: CodeNetwork, Message: a.Host + " answered something that isn't from a Procy server."}
	}
	info := out.Data
	if info.ClientID != id {
		return Info{}, otherDevice(id)
	}
	info.ClientName, info.User = plain.Text(info.ClientName), plain.Text(info.User)
	if info.Encrypted {
		if _, err := session.ParseFingerprint(info.DeviceKey); err != nil {
			return info, refusal(session.CodeWrongKey, "The server named a device key that isn't one.", false)
		}
	}
	info.Plain = strings.HasPrefix(api.Root(a.Host), "http://")
	return info, nil
}

// otherDevice is an answer of the server for another device than the one asked for: nothing is sent to it.
func otherDevice(id string) *Error {
	return refusal(session.CodeWrongKey, "The server answered for another device than "+id+". Nothing was sent to it.", false)
}

// httpRefusal reads the error JSON of an answer with Procy-Connect.
func httpRefusal(a *auth.Auth, status int, b []byte, endToEnd bool) *Error {
	var e struct {
		Errors []struct{ Code, Title, Detail string } `json:"errors"`
	}
	code, message := "", ""
	if json.Unmarshal(b, &e) == nil && len(e.Errors) > 0 {
		code, message = e.Errors[0].Code, e.Errors[0].Title
		if message == "" {
			message = e.Errors[0].Detail
		}
	}
	switch {
	case status == http.StatusUnauthorized:
		code, message = "unauthorized", capital(a.Why().Error())+"."
	case code == "" && status == http.StatusTooManyRequests:
		code = "transfer_limit"
	case code == "" && passingStatus(status):
		code = "server_error" // the server failed, it didn't refuse
	case code == "":
		code = "forbidden"
	}
	return refusal(code, message, endToEnd)
}

func networkError(host string, err error) *Error {
	var pe *netcfg.ProxyError
	var ce *netcfg.CertError
	var e *Error
	switch {
	case errors.As(err, &e):
		return e
	case errors.As(err, &pe):
		return &Error{Exit: ExitError, Code: CodeNetwork, Message: pe.Error()}
	case errors.As(err, &ce):
		return &Error{Exit: ExitError, Code: CodeNetwork, Message: ce.Error()}
	}
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	return &Error{Exit: ExitError, Code: CodeNetwork, Passing: true, Message: fmt.Sprintf("Can't reach %s: %v", host, err)}
}

// Stream is one connection. It is a net.Conn without deadlines; CloseWrite ends this computer's direction.
type Stream struct {
	Info Info
	ws   *wsConn
	conn session.Conn // the session in mode device, else ws
	// plain: mode server on a server that didn't offer half_close, which ignores procy's eof there; CloseWrite then
	// ends the connection both ways, as a port tunnel does. With half_close the eof is sent as in mode device.
	plain bool
	ended atomic.Bool // CloseWrite ended a plain stream: reads end as at an end
	// keep attaches a resumable stream again after its path broke; nil when the connection isn't resumable.
	keep     *keeper
	wroteEOF atomic.Bool // CloseWrite was called
	readEOF  atomic.Bool // Read returned io.EOF
}

// Resumable tells whether the connection continues after a break of its path.
func (s *Stream) Resumable() bool { return s.keep != nil }

// gracefulEnd: both directions ended here, so that Close lets the stream finish by itself.
func (s *Stream) gracefulEnd() bool { return s.wroteEOF.Load() && s.readEOF.Load() }

// Open opens one connection to the device: one websocket, with TLS to the device inside it when the server offers
// mode device. Nothing else is tried after a refusal.
func (d *Device) Open(ctx context.Context) (*Stream, error) {
	o, a := d.o, d.a
	e2e := o.endToEnd()
	q := url.Values{"client_id": {d.id}, "host": {o.host()}, "port": {strconv.Itoa(o.Port)}, "key": {d.keyFP}, "scheme": {o.scheme()}}
	if e2e {
		q.Set("end_to_end", "1")
	}
	dialer, err := netcfg.Dialer()
	if err != nil {
		return nil, &Error{Exit: ExitError, Code: CodeNetwork, Message: err.Error()}
	}
	address := "ws" + strings.TrimPrefix(api.Root(a.Host), "http") + "/ws/connect?" + q.Encode()
	var ws *websocket.Conn
	res, err := request(ctx, a, func(h http.Header) (*http.Response, error) {
		var res *http.Response
		var err error
		ws, res, err = dialer.DialContext(ctx, address, h)
		if res == nil && err != nil {
			return nil, err
		}
		if err == nil {
			return res, nil
		}
		return res, nil // an answer other than the upgrade: read below
	})
	if err != nil {
		return nil, networkError(a.Host, err)
	}
	if ws == nil {
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if res.Header.Get("Procy-Connect") == "" {
			if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
				return nil, oldServer(e2e, o.Device)
			}
			return nil, foreign(a.Host, res.StatusCode)
		}
		return nil, httpRefusal(a, res.StatusCode, b, e2e)
	}
	ws.SetReadLimit(1 << 20)
	c := newWSConn(ws)
	stop := context.AfterFunc(ctx, func() { _ = ws.NetConn().Close() })
	ans, err := c.readAnswer()
	if err != nil {
		stop()
		_ = c.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, networkError(a.Host, err)
	}
	if !ans.OK {
		stop()
		_ = c.Close()
		return nil, refusal(ans.Code, ans.Message, e2e)
	}
	if ans.ClientID != d.id { // before a byte is sent
		stop()
		_ = c.Close()
		return nil, otherDevice(d.id)
	}
	info := Info{
		Version: ans.V, ClientID: ans.ClientID, ClientName: plain.Text(ans.ClientName), User: plain.Text(ans.User), Online: true,
		Reason: ans.Reason, ConnectionID: ans.ConnectionID, Plain: d.info.Plain, Direct: ans.Direct, Path: session.PathRelay,
	}
	if info.ClientName == "" {
		info.ClientName = d.info.ClientName
	}
	way, err := path(ans.Direct)
	if err == nil {
		info.Encrypted = ans.Mode == "device"
		err = mustBeDirect(info) // before a byte is sent
	}
	if err != nil {
		stop()
		_ = c.Close()
		return nil, err
	}
	switch ans.Mode {
	case "server":
		stop()
		if e2e { // before a byte is sent
			_ = c.Close()
			return nil, &Error{Exit: ExitNotE2E, Code: "device_old", Message: "The server offered a connection that isn't " +
				"encrypted to " + info.ClientName + ", and you asked for end to end. Nothing was sent."}
		}
		c.start()
		s := &Stream{Info: info, ws: c, conn: c, plain: !ans.HalfClose}
		d.seen.mark()
		d.tell(info)
		return s, nil
	case "device":
	default:
		stop()
		_ = c.Close()
		return nil, &Error{Exit: ExitError, Code: CodeNetwork, Message: "The server answered a mode that this procy doesn't know: " +
			plain.Text(ans.Mode) + ". Update procy."}
	}
	if _, err := session.ParseFingerprint(ans.DeviceKey); err != nil ||
		d.info.DeviceKey != "" && ans.DeviceKey != d.info.DeviceKey {
		stop()
		_ = c.Close()
		return nil, refusal(session.CodeWrongKey, "The server named another key for "+info.ClientName+
			" than before. Nothing was sent to it.", false)
	}
	stop() // session.Dial closes raw itself when ctx ends during the setup
	info.DeviceKey = ans.DeviceKey
	// Resuming is offered only when the server routes it for this connection; an old server or device never sees
	// anything of it.
	offer := ans.Resume >= session.ResumeVersion && ans.ConnectionID != "" && resumeOn()
	c.resumable(offer)
	c.start()
	_, dial := sessionFuncs()
	so := session.DialOptions{
		Key: d.key, PeerKey: ans.DeviceKey, ALPN: session.ALPNPerson, Hello: session.Hello{Target: o.Target()}, Resume: offer,
		Budget: dialBudget,
	}
	why := d.directOptions(&so, way, ans.Direct)
	inner, err := dial(ctx, c, so, d.keyFP)
	if err != nil {
		_ = c.Close()
		var nd *session.NoDirectError
		if errors.As(err, &nd) {
			return nil, noDirect(info.ClientName, nd.Code)
		}
		var r *session.Refused
		if errors.As(err, &r) {
			return nil, refusal(r.Code, r.Message, false)
		}
		if e := c.endErr(); e != nil {
			return nil, e
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The websocket broke during the setup: another try may get through. A failed check of the device's key
		// isn't passing: it is never tried again.
		broke := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
		var ne net.Error
		broke = broke || errors.As(err, &ne)
		return nil, &Error{Exit: ExitError, Code: CodeNetwork, Passing: broke, Message: "The encrypted connection to " + info.ClientName +
			" didn't open: " + err.Error()}
	}
	if session.TrafficOf(inner).Path == session.PathDirect {
		info.Path = session.PathDirect
	} else {
		info.NoDirect = why()
	}
	s := &Stream{Info: info, ws: c, conn: inner}
	if rs, ok := inner.(*session.Stream); ok {
		s.keep = newKeeper(d, s, rs, ans.ConnectionID, ans.DeviceKey, c)
		go s.keep.run()
	} else if offer {
		c.resumable(false) // the device didn't agree: the times of other connections
	}
	d.seen.mark()
	d.tell(info)
	return s, nil
}

// tell writes the line about a connection, as Options say.
func (d *Device) tell(i Info) {
	if d.o.Out == nil {
		return
	}
	switch {
	case !d.o.Quiet:
		_, _ = fmt.Fprintln(d.o.Out, Connected(i))
	case !i.Encrypted:
		_, _ = fmt.Fprintln(d.o.Out, Sentence(i))
	}
}

func (s *Stream) Read(p []byte) (int, error) {
	n, err := s.conn.Read(p)
	if s.keep != nil {
		switch {
		case errors.Is(err, io.EOF):
			s.readEOF.Store(true)
		case err != nil:
			if e := s.keep.endError(); e != nil {
				return n, e
			}
		}
		return n, err
	}
	if err != nil && s.ended.Load() && s.ws.endErr() == nil {
		return n, io.EOF
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if e := s.ws.endErr(); e != nil {
			return n, e
		}
	}
	return n, err
}

func (s *Stream) Write(p []byte) (int, error) {
	n, err := s.conn.Write(p)
	if err != nil && s.keep != nil {
		if e := s.keep.endError(); e != nil {
			return n, e
		}
		return n, err
	}
	if err != nil {
		if e := s.ws.endErr(); e != nil {
			return n, e
		}
	}
	return n, err
}

// CloseWrite tells the other end that no more bytes come from here: inside TLS in mode device, with an eof in mode
// server where the server offered half_close (it passes it on to the device; reads go on until the device's end).
// A server that didn't ignores the eof, and the device would never learn of it: the stream is closed instead, both
// ways, and its reads end as at an end.
func (s *Stream) CloseWrite() error {
	s.wroteEOF.Store(true)
	if s.plain {
		s.ended.Store(true)
		return s.Close()
	}
	return s.conn.CloseWrite()
}

// Close ends the connection. A resumable one that ended both directions here finishes by itself (its last
// acknowledgements, perhaps after a cut), for a moment at most; else the device is told to close its side at once
// (ABORT), also while it is paused.
func (s *Stream) Close() error {
	if s.keep != nil {
		s.keep.close() // the stream closes its attachment, after ABORT
		return nil
	}
	err := s.conn.Close()
	_ = s.ws.Close()
	return err
}

// Ended returns how the server ended the connection, or nil.
func (s *Stream) Ended() *Error {
	if s.keep != nil {
		return s.keep.current().endErr()
	}
	return s.ws.endErr()
}

// LocalAddr is this computer.
func (s *Stream) LocalAddr() net.Addr { return addr("procy") }

// RemoteAddr is the device.
func (s *Stream) RemoteAddr() net.Addr { return addr(s.Info.ClientName) }

// SetDeadline isn't supported.
func (s *Stream) SetDeadline(time.Time) error { return errors.ErrUnsupported }

// SetReadDeadline isn't supported.
func (s *Stream) SetReadDeadline(time.Time) error { return errors.ErrUnsupported }

// SetWriteDeadline isn't supported.
func (s *Stream) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

type addr string

func (a addr) Network() string { return "procy" }
func (a addr) String() string  { return string(a) }
