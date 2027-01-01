package connect

// Direct connections: the session with the device is set up through the server as always, and its bytes then go straight
// between this computer and the device (share/session, section 11 of its PROTOCOL.md). Whether they do is the person's
// choice (--path, PROCY_PATH), else the organization's, which comes with the server's answer.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/pohcee/procy-server/share/direct"
	"github.com/pohcee/procy-server/share/session"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// EnvPath is the way of connections when --path doesn't say it.
const EnvPath = "PROCY_PATH"

// ExitNoDirect: the connection had to be direct, and couldn't.
const ExitNoDirect = 5

// Direct is what the server says about direct connections.
type Direct struct {
	Path string   `json:"path"` // the organization's choice: a session.Path constant
	STUN []string `json:"stun"` // host:port
	// Unlikely: nobody reached the device directly lately.
	Unlikely bool `json:"unlikely"`
}

// ParsePath reads a way as people write it: relay, direct-first or direct.
func ParsePath(s string) (string, error) {
	switch p := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_"); p {
	case session.PathRelay, session.PathDirectFirst, session.PathDirect:
		return p, nil
	}
	return "", fmt.Errorf("%q isn't a path: use relay, direct-first or direct", plain.Text(s))
}

// SetPath makes a way the one of this program and of the programs that it starts (ssh runs procy connect).
func SetPath(s string) error {
	p, err := ParsePath(s)
	if err != nil {
		return err
	}
	return os.Setenv(EnvPath, p)
}

// envPath is the way that PROCY_PATH names; "": none.
func envPath() (string, error) {
	v := os.Getenv(EnvPath)
	if strings.TrimSpace(v) == "" {
		return "", nil
	}
	p, err := ParsePath(v)
	if err != nil {
		return "", &Error{Exit: ExitError, Code: "bad_request", Message: EnvPath + ": " + err.Error() + "."}
	}
	return p, nil
}

// NoTunnel says why no port tunnel may be opened where the server is too old for connections: the setting that refuses
// it. "": it may.
func NoTunnel() string {
	switch p, err := envPath(); {
	case EnvEndToEnd():
		return "PROCY_END_TO_END is set, so no tunnel is used."
	case err != nil:
		return err.Error()
	case p == session.PathDirect:
		return "The connection has to be direct (--path or PROCY_PATH), so no tunnel is used."
	}
	return ""
}

// mustDirect: the person allows only direct connections.
func mustDirect() bool {
	p, _ := envPath()
	return p == session.PathDirect
}

// path is the way of a connection: the person's choice, else the organization's.
func path(d *Direct) (string, error) {
	p, err := envPath()
	if p != "" || err != nil {
		return p, err
	}
	if d != nil && d.Path != "" {
		if p, err := ParsePath(d.Path); err == nil {
			return p, nil
		}
	}
	return session.PathRelay, nil
}

// noDirect is the refusal of a connection that has to be direct. Nothing of it was sent.
func noDirect(name, code string) *Error {
	what := ""
	switch code {
	case codeServerDirect:
		what = "This Procy server can't introduce direct connections yet."
	case session.CodeDirectUnsupported:
		what = "The Procy client of " + name + " has to be updated for it."
	case session.CodeDirectRefused:
		what = name + " doesn't accept direct connections."
	case session.CodeDirectBusy:
		what = name + " has too many direct connections now."
	default:
		what = "The two networks don't allow one. Firewalls on both sides have to let UDP out."
	}
	return &Error{Exit: ExitNoDirect, Code: code, Message: "There is no direct connection to " + name +
		", and it has to be direct. " + what + " Nothing was sent."}
}

// codeServerDirect is procy's own.
const codeServerDirect = "server_update_needed"

// directOptions are the direct part of the options of a session with the device; done tells which way was taken.
func (d *Device) directOptions(o *session.DialOptions, way string, offered *Direct) (why func() string) {
	var mu sync.Mutex
	code := ""
	why = func() string {
		mu.Lock()
		defer mu.Unlock()
		return code
	}
	if way == session.PathRelay || offered == nil {
		return why
	}
	links, err := linksFor(offered.STUN)
	if err != nil {
		code = session.CodeNoDirect
		if way == session.PathDirect {
			o.Path = way // without links, the session refuses it
		}
		return why
	}
	o.Path, o.Links = way, links
	if offered.Unlikely && way == session.PathDirectFirst {
		o.DirectWait = session.ShortDirectWait
	}
	o.Report = func(r session.PathReport) {
		mu.Lock()
		defer mu.Unlock()
		if code = r.Why; code == session.CodeNoDirect && links.making(o.PeerKey) {
			code = "" // another connection makes the link now; this one didn't wait for it, and nothing is wrong
		}
	}
	return why
}

// directs are the direct links of this program, for each list of STUN servers (one, unless the server changes it). They
// last as long as the program: the connections of a forward share a link.
var directs = struct {
	sync.Mutex
	links map[string]*links
}{links: map[string]*links{}}

func linksFor(stun []string) (*links, error) {
	key := strings.Join(stun, " ")
	directs.Lock()
	defer directs.Unlock()
	if l := directs.links[key]; l != nil {
		return l, nil
	}
	urls := make([]string, len(stun))
	for i, s := range stun {
		urls[i] = "stun:" + s
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(400) // many small packets and little that lives: a fast connection gains a quarter
	}
	n, err := direct.NewNet(urls, direct.Port{}, nil)
	if err != nil {
		return nil, err
	}
	p, err := direct.NewPeers(n)
	if err != nil {
		n.Close()
		return nil, err
	}
	l := &links{Peers: p}
	directs.links[key] = l
	return l, nil
}

// links remember for the next runs of procy where a link failed: each procy ssh is a program of its own, and would wait
// for it again.
type links struct {
	*direct.Peers
	made sync.Map // the peer of each link that isn't finished
}

// failedFor is how long after a failure no procy waits for a direct connection to the same device (direct_first).
const failedFor = 2 * time.Minute

func (l *links) Busy(peer string) bool {
	return l.Peers.Busy(peer) || l.Link(peer) == "" && failedLately(peer)
}

// making: a link to peer is being made, and none failed lately.
func (l *links) making(peer string) bool {
	return l.Link(peer) == "" && l.Peers.Busy(peer) && !failedLately(peer)
}

func (l *links) Connect(ctx context.Context, link string, answers []string) error {
	err := l.Peers.Connect(ctx, link, answers)
	if peer, ok := l.made.LoadAndDelete(link); ok {
		noteDirect(peer.(string), err != nil)
	}
	return err
}

func (l *links) Offer(ctx context.Context, peer string) (string, []string, error) {
	link, offers, err := l.Peers.Offer(ctx, peer)
	if err == nil {
		l.made.Store(link, peer)
	}
	return link, offers, err
}

// failuresFile is the file of the devices, by the fingerprint of their key, with the time of the last failure.
func failuresFile() (string, error) {
	dir, err := auth.ConfigDir()
	return filepath.Join(dir, "direct-failed.json"), err
}

func readFailures() map[string]time.Time {
	all := map[string]time.Time{}
	if name, err := failuresFile(); err == nil {
		if b, err := os.ReadFile(name); err == nil { //nolint:gosec // G304: our own file
			_ = json.Unmarshal(b, &all)
		}
	}
	for k, at := range all {
		if age := time.Since(at); age < 0 || age > failedFor {
			delete(all, k)
		}
	}
	return all
}

func failedLately(peer string) bool {
	_, ok := readFailures()[peer]
	return ok
}

// noteDirect remembers how the last try went. A file that can't be written only costs the next procy a few seconds.
func noteDirect(peer string, failed bool) {
	all := readFailures()
	if _, was := all[peer]; was == failed {
		return // also: the time of the first failure stays, so that there is a new try after failedFor
	}
	delete(all, peer)
	if failed {
		all[peer] = time.Now()
	}
	name, err := failuresFile()
	if err != nil {
		return
	}
	b, _ := json.Marshal(all)
	f, err := os.CreateTemp(filepath.Dir(name), ".direct-failed-*")
	if err != nil {
		return
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), name)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
}
