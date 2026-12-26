package shared

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pohcee/procy-server/share/storage/gcs"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/gcsremote"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// Options of New.
type Options struct {
	// Server returns the Procy server with the person's sign-in, for each request.
	Server   func(ctx context.Context) (*api.Server, error)
	Computer string // this one's name, which administrators see
	Mount    string // where the drive is, which administrators see
	ReadOnly bool   // the person asked for it
	// Check may refuse the place in the bucket that a token is for, as remote.Options.Check does an account: shared
	// storage that an administrator moved elsewhere is another drive.
	Check func(*remote.Info) error
	// Client are options of the bucket's client, such as Endpoint and HTTP in tests. Bucket and Tokens are set.
	Client   gcs.Options
	CacheDir string // on the disk whose free space the drive tells
	Log      *slog.Logger
	Quick    bool // tests: short pauses
}

// The texts that people see.
const (
	msgReadOnly = "Read only: your access to shared storage lets you read this folder, not change it."
	msgFull     = "Shared storage is full: it is over its size limit. What you saved stays on this computer and is uploaded when there is room again."
	msgEnded    = "An administrator ended this session of shared storage."
	msgNoAccess = "You have no access to shared storage: an administrator gives it to user groups on the website (Settings, Cloud storage, Shared storage)."
	msgOld      = "This Procy server has no shared storage (it needs a newer Procy server)."
)

// Codes of the ends of a Link (remote.ConnectError.Code).
const (
	CodeEnded    = "session_ended"
	CodeNoAccess = "no_access"
	CodeMoved    = "moved"
)

// token is the server's answer to POST /shared-storage/token.
type token struct {
	Bucket    string    `json:"bucket"`
	Root      string    `json:"root"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	Rules     Rules     `json:"rules"`
	Full      bool      `json:"full"` // Procy storage is over its limit
	// StorageFull (procy-server 0.45.0, for a session with the capability storage_full): Procy storage is full, and the
	// token can still delete. New data is refused here. Without it (an older server) a token of full storage is read only.
	StorageFull bool `json:"storage_full"`
}

// full tells whether nothing new may be written.
func (t token) full() bool { return t.Full || t.StorageFull }

// fullReadOnly tells whether the token is read only because storage is full: an older server, or a session that was
// opened before the server knew storage_full. The drive says that it is full, not read only.
func (t token) fullReadOnly() bool {
	return (t.Full || t.StorageFull) && (!t.StorageFull || !t.Rules.AnyWrite())
}

// Link is shared storage for the drive: the remote of its vfs, and how it is connected, as remote.Client is for a
// device's folder. Its tokens come from the server, with the person's rules; it opens a session there, reports with
// each new token what was transferred, and closes the session when it ends.
type Link struct {
	o     Options
	log   *slog.Logger
	retry chan struct{}
	ended chan struct{} // closed when the server ended the session, or access did: the drive goes

	mu       sync.Mutex
	state    remote.State
	changed  chan struct{}
	session  string
	baseUp   int64 // what was transferred before the session began (an earlier one that the server forgot)
	baseDown int64
	tok      token
	r        *gcsremote.Remote
	born     int64
}

// New makes a Link; Run connects it.
func New(o Options) *Link {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Link{
		o: o, log: o.Log, retry: make(chan struct{}, 1), ended: make(chan struct{}),
		state: remote.State{Phase: remote.Connecting}, changed: make(chan struct{}), born: time.Now().Truncate(time.Second).UnixNano(),
	}
}

// State returns how the link is, and a channel that is closed when that changes.
func (l *Link) State() (remote.State, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state, l.changed
}

func (l *Link) setLocked(s remote.State) {
	if s.Phase != remote.Connected && s.Info.Account == "" {
		s.Info = l.state.Info
	}
	l.state = s
	close(l.changed)
	l.changed = make(chan struct{})
}

// Retry asks the server for a token at once. Nobody is asked anything, so the asker isn't used.
func (l *Link) Retry(remote.Asker) {
	select {
	case l.retry <- struct{}{}:
	default:
	}
}

// SetUnsaved is for the list of a device's drives; the server doesn't keep it for shared storage.
func (l *Link) SetUnsaved(int, int64) {}

// Ended is closed when the drive can't go on: an administrator ended the session, the person has no access any more,
// or shared storage is elsewhere now. State tells why.
func (l *Link) Ended() <-chan struct{} { return l.ended }

// Session returns the id of the server's session, or "".
func (l *Link) Session() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.session
}

func (l *Link) pause(fails int) time.Duration {
	if l.o.Quick {
		return 50 * time.Millisecond
	}
	return min(time.Duration(1<<min(fails, 6))*time.Second, time.Minute)
}

// next is when a token is asked for again: well before it runs out, and often while storage is full, so that saves
// go on soon after there is room.
func (l *Link) next(t token) time.Duration {
	if l.o.Quick {
		return 200 * time.Millisecond
	}
	if t.full() {
		return 2 * time.Minute
	}
	return max(time.Until(t.ExpiresAt)-3*time.Minute, 30*time.Second)
}

// Run keeps the link connected until ctx ends, or the server ends the session. Then the session is closed.
func (l *Link) Run(ctx context.Context) {
	defer l.close()
	wait, fails := time.Duration(0), 0
	for {
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-l.retry:
		case <-ctx.Done():
			t.Stop()
			return
		}
		t.Stop()
		if l.isEnded() {
			return
		}
		next, err := l.refresh(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case l.isEnded():
			return
		case err == nil:
			wait, fails = next, 0
		default:
			fails++
			wait = l.pause(fails)
			var ce *remote.ConnectError
			if errors.As(err, &ce) && ce.Stop {
				wait = time.Hour // until Retry, after the person signed in again
			}
			l.log.Warn("shared storage: no new token", "err", err)
		}
	}
}

func (l *Link) isEnded() bool {
	select {
	case <-l.ended:
		return true
	default:
		return false
	}
}

// end stops the drive for good.
func (l *Link) end(err *remote.ConnectError) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isEnded() {
		return
	}
	l.log.Warn("shared storage: the session ends", "why", err.Message)
	err.Stop = true
	l.setLocked(remote.State{Phase: remote.Stopped, Err: err})
	close(l.ended)
}

// failed notes an error of a refresh. A token that is still good keeps the drive connected meanwhile.
func (l *Link) failed(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ce *remote.ConnectError
	switch {
	case errors.As(err, &ce) && ce.Stop:
		l.setLocked(remote.State{Phase: remote.Stopped, Err: err})
	case l.tok.Token != "" && time.Until(l.tok.ExpiresAt) > ahead:
		// connected still
	default:
		l.setLocked(remote.State{Phase: remote.Waiting, Err: err})
	}
}

// refresh opens the session, or reports on it, and gets a new token.
func (l *Link) refresh(ctx context.Context) (time.Duration, error) {
	s, err := l.o.Server(ctx)
	if err != nil {
		// Signed out is a ConnectError that stops (drive.mounted.header); anything else, such as no network when the
		// organization's token is renewed, passes.
		l.failed(err)
		return 0, err
	}
	l.mu.Lock()
	id := l.session
	l.mu.Unlock()
	if id == "" {
		var opened struct {
			ID string `json:"id"`
		}
		err = s.Do(ctx, http.MethodPost, "/shared-storage/sessions",
			map[string]any{"computer": l.o.Computer, "mount": l.o.Mount, "read_only": l.o.ReadOnly,
				"capabilities": []string{"storage_full"}}, &opened)
		if err == nil && opened.ID == "" {
			err = errors.New("the server answered no session")
		}
		if err != nil {
			return 0, l.refused(err)
		}
		id = opened.ID
		up, down := l.Transferred()
		l.mu.Lock()
		l.session, l.baseUp, l.baseDown = id, up, down
		l.mu.Unlock()
		l.log.Info("shared storage: session opened", "id", id)
	} else {
		err = l.report(ctx, s, id)
		if api.Status(err) == http.StatusNotFound && !routeMissing(err) {
			// The server forgot the session (it heard nothing for long): a new one, which counts from now on.
			l.mu.Lock()
			l.session = ""
			l.mu.Unlock()
			l.log.Warn("shared storage: the server doesn't know the session any more; a new one is opened", "id", id)
			l.Retry(nil)
			return 0, err
		}
		if err != nil {
			return 0, l.refused(err)
		}
	}
	var t token
	if err := s.Do(ctx, http.MethodPost, "/shared-storage/token", map[string]any{"session_id": id, "read_only": l.o.ReadOnly}, &t); err != nil {
		return 0, l.refused(err)
	}
	if err := l.take(t); err != nil {
		return 0, err
	}
	return l.next(t), nil
}

// refused is the error of a request of a refresh: the end of the drive for some answers.
func (l *Link) refused(err error) error {
	var e *api.Error
	if !errors.As(err, &e) {
		l.failed(err)
		return err
	}
	switch {
	case e.Status == http.StatusUnauthorized:
		err = &remote.ConnectError{Code: remote.CodeUnauthorized, Message: "The server doesn't accept your sign-in any more. Run: procy login", Stop: true}
		l.failed(err)
		return err
	case e.Status == http.StatusGone:
		l.end(&remote.ConnectError{Code: CodeEnded, Message: msgEnded})
	case e.Status == http.StatusForbidden && e.Code == CodeNoAccess:
		l.end(&remote.ConnectError{Code: CodeNoAccess, Message: msgNoAccess})
	case e.Status == http.StatusNotFound && routeMissing(e):
		l.end(&remote.ConnectError{Code: "update", Message: msgOld})
	case e.Status == http.StatusForbidden || e.Status == http.StatusNotFound || e.Status == http.StatusConflict:
		// shared storage is off, or another refusal that only the server's message explains
		l.end(&remote.ConnectError{Code: cmp.Or(e.Code, "refused"), Message: sentence("Shared storage can't be used: " + e.Message)})
	default:
		l.failed(err)
		return err
	}
	return err
}

// take uses a new token.
func (l *Link) take(t token) error {
	if t.Token == "" || gcs.ValidBucket(t.Bucket) != nil || t.Root != "" && !strings.HasSuffix(t.Root, "/") || strings.HasPrefix(t.Root, "/") {
		err := fmt.Errorf("the server's answer about shared storage can't be used (bucket %q, folder %q)", t.Bucket, t.Root)
		l.failed(err)
		return err
	}
	// The time is the server's: a clock here that is off would make a good token look run out, or the other way.
	if left := time.Until(t.ExpiresAt); left < 2*ahead || left > time.Hour {
		l.log.Warn("shared storage: the token's expiry doesn't fit this computer's clock; it is taken as 14 minutes", "expires_at", t.ExpiresAt)
		t.ExpiresAt = time.Now().Add(14 * time.Minute)
	}
	info := remote.Info{
		Account: "gs://" + t.Bucket + "/" + t.Root, Encrypted: true, CaseSensitive: true,
		ReadOnly: l.o.ReadOnly || !t.fullReadOnly() && !t.Rules.AnyWrite(),
	}
	if l.o.Check != nil {
		if err := l.o.Check(&info); err != nil {
			l.end(&remote.ConnectError{Code: CodeMoved, Message: "An administrator moved shared storage to another place. Mount it again: procy mount shared"})
			return err
		}
	}
	l.mu.Lock()
	r := l.r
	moved := r != nil && (l.tok.Bucket != t.Bucket || l.tok.Root != t.Root)
	l.mu.Unlock()
	if moved {
		l.end(&remote.ConnectError{Code: CodeMoved, Message: "An administrator moved shared storage to another place. Mount it again: procy mount shared"})
		return errors.New("shared storage moved")
	}
	if r == nil {
		o := l.o.Client
		o.Bucket, o.Tokens = t.Bucket, l
		if o.UserAgent == "" {
			o.UserAgent = "procy-drive/1"
		}
		client, err := gcs.New(o)
		if err == nil {
			r, err = gcsremote.New(gcsremote.Options{Client: client, Prefix: t.Root, CacheDir: l.o.CacheDir, Log: l.log})
		}
		if err != nil {
			l.failed(err)
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.r, l.tok = r, t
	l.setLocked(remote.State{Phase: remote.Connected, Info: info})
	return nil
}

// close closes the session on the server, unless the server ended it.
func (l *Link) close() {
	l.mu.Lock()
	id := l.session
	gone := isCode(l.state.Err, CodeEnded)
	l.mu.Unlock()
	if id == "" || gone {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := l.o.Server(ctx)
	if err == nil {
		// the last totals first: a short session is counted too
		if err := l.report(ctx, s, id); err != nil {
			l.log.Warn("shared storage: the last report of the session failed", "err", err)
		}
		err = s.Do(ctx, http.MethodDelete, "/shared-storage/sessions/"+url.PathEscape(id), nil, nil)
	}
	if err != nil && api.Status(err) != http.StatusGone && api.Status(err) != http.StatusNotFound {
		l.log.Warn("shared storage: the session can't be closed; the server ends it when it hears no more", "err", err)
		return
	}
	l.log.Info("shared storage: session closed", "id", id)
}

// report tells the server what was transferred since the session began, not since the last report: a report that is
// sent twice counts once.
func (l *Link) report(ctx context.Context, s *api.Server, id string) error {
	up, down := l.Transferred()
	l.mu.Lock()
	up, down = up-l.baseUp, down-l.baseDown
	l.mu.Unlock()
	return s.Do(ctx, http.MethodPut, "/shared-storage/sessions/"+url.PathEscape(id),
		map[string]any{"bytes_written": up, "bytes_read": down}, nil)
}

// routeMissing tells whether err is the 404 of a server that doesn't have the route (an older one).
func routeMissing(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound && e.Code == "" && e.Message == ""
}

func isCode(err error, code string) bool {
	var ce *remote.ConnectError
	return errors.As(err, &ce) && ce.Code == code
}

// ahead: a token that runs out sooner than this isn't used, so that a request doesn't fail half way.
const ahead = 30 * time.Second

// errNoToken is like Google's answer to a missing token, so that the drive takes it as offline.
var errNoToken = &gcs.Error{Op: "token", Status: http.StatusUnauthorized, Message: "no access token for shared storage from the Procy server"}

// Token is the access token for the bucket (gcs.TokenSource). It waits a little for a new one.
func (l *Link) Token(ctx context.Context) (string, error) {
	wait := 30 * time.Second
	if l.o.Quick {
		wait = time.Second
	}
	limit := time.NewTimer(wait)
	defer limit.Stop()
	asked := false
	for {
		l.mu.Lock()
		t, changed := l.tok, l.changed
		l.mu.Unlock()
		if t.Token != "" && time.Until(t.ExpiresAt) > ahead && !l.isEnded() {
			return t.Token, nil
		}
		if l.isEnded() {
			return "", errNoToken
		}
		if !asked {
			asked = true
			l.Retry(nil)
		}
		select {
		case <-changed:
		case <-limit.C:
			return "", errNoToken
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// now returns the remote and the rules of the last token.
func (l *Link) now() (*gcsremote.Remote, token, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r == nil {
		return nil, token{}, remote.ErrOffline
	}
	return l.r, l.tok, nil
}

// mayChange is nil if the person may change path now as c does; else what a program is told. While storage is full,
// only new data is refused, so that people can delete files to make room; with an older server everything is.
func (l *Link) mayChange(t token, path string, c vfs.Change) error {
	switch {
	case l.o.ReadOnly:
		return &remote.Error{Code: remote.CodeReadOnly, Message: "Read only: shared storage was mounted read only."}
	case t.fullReadOnly():
		return &remote.Error{Code: remote.CodeNoSpace, Message: msgFull}
	case !t.Rules.Writable(path):
		return &remote.Error{Code: remote.CodeReadOnly, Message: msgReadOnly}
	case t.StorageFull && c == vfs.ChangeWrite:
		return &remote.Error{Code: remote.CodeNoSpace, Message: msgFull}
	}
	return nil
}

// readOnly is how path is shown: read only if the person may not change it, but for full storage, which is told
// otherwise.
func (l *Link) readOnly(t token, path string) bool {
	return !t.fullReadOnly() && l.mayChange(t, path, vfs.ChangeRemove) != nil
}

// Note says that shared storage is full, or is "".
func (l *Link) Note() string {
	_, t, err := l.now()
	switch {
	case err != nil || !t.full():
		return ""
	case t.StorageFull && !l.o.ReadOnly && t.Rules.AnyWrite():
		return msgFull + " Deleting files makes room."
	}
	return msgFull
}

// WriteCheck tells programs at once that they may not change a path: syscall.EROFS for a folder that the person may
// only read, syscall.ENOSPC for new data while shared storage is full.
func (l *Link) WriteCheck(path string, c vfs.Change) error {
	_, t, err := l.now()
	if err != nil {
		return nil //nolint:nilerr // not known yet: the save says it
	}
	switch remote.Code(l.mayChange(t, path, c)) {
	case remote.CodeNoSpace:
		return syscall.ENOSPC
	case remote.CodeReadOnly:
		return syscall.EROFS
	}
	return nil
}

func base(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

func child(path, name string) string {
	if path == "" {
		return name
	}
	return path + "/" + name
}

// Stat returns a file or folder.
func (l *Link) Stat(ctx context.Context, path string) (*remote.Entry, error) {
	r, t, err := l.now()
	if err != nil {
		return nil, err
	}
	if t.Rules.Only(path) { // the token reaches what is in it, not the name of the folder itself
		return &remote.Entry{Name: base(path), Dir: true, MTime: l.born, ReadOnly: l.readOnly(t, child(path, "x"))}, nil
	}
	if t.Rules.Readable(path) {
		e, err := r.Stat(ctx, path)
		if e != nil {
			e.ReadOnly = e.ReadOnly || l.readOnly(t, path)
		}
		return e, err
	}
	if _, ok := t.Rules.Leading(path); ok {
		return &remote.Entry{Name: base(path), Dir: true, MTime: l.born, ReadOnly: true}, nil
	}
	return nil, &remote.Error{Code: remote.CodeNotFound, Message: "It isn't in shared storage, or you may not see it."}
}

// List returns what is in a folder. Of a folder that the person may not read, only the folders that lead to those
// that they may are shown.
func (l *Link) List(ctx context.Context, path string) ([]remote.Entry, error) {
	r, t, err := l.now()
	if err != nil {
		return nil, err
	}
	if t.Rules.Readable(path) {
		all, err := r.List(ctx, path)
		if remote.Code(err) == remote.CodeNotFound && t.Rules.Only(path) {
			return []remote.Entry{}, nil // a folder of a rule that has nothing yet
		}
		for i := range all {
			all[i].ReadOnly = all[i].ReadOnly || l.readOnly(t, child(path, all[i].Name))
		}
		return all, err
	}
	names, ok := t.Rules.Leading(path)
	if !ok {
		return nil, &remote.Error{Code: remote.CodeNotFound, Message: "It isn't in shared storage, or you may not see it."}
	}
	all := make([]remote.Entry, 0, len(names))
	for _, name := range names {
		ro := !t.Rules.Readable(child(path, name)) || l.readOnly(t, child(path, name)+"/x")
		all = append(all, remote.Entry{Name: name, Dir: true, MTime: l.born, ReadOnly: ro})
	}
	return all, nil
}

// Read reads a file.
func (l *Link) Read(ctx context.Context, path string, off, length int64, x *remote.Expect, each func([]byte) error) (*remote.Entry, error) {
	r, t, err := l.now()
	if err != nil {
		return nil, err
	}
	if !t.Rules.Readable(path) {
		return nil, &remote.Error{Code: remote.CodeDenied, Message: "You may not read this in shared storage."}
	}
	return r.Read(ctx, path, off, length, x, each)
}

// Put saves a file.
func (l *Link) Put(ctx context.Context, path string, size, mtime int64, x *remote.Expect, from io.ReaderAt) (*remote.Entry, error) {
	r, t, err := l.now()
	if err != nil {
		return nil, err
	}
	if err := l.mayChange(t, path, vfs.ChangeWrite); err != nil {
		return nil, err
	}
	return r.Put(ctx, path, size, mtime, x, from)
}

// SetTime sets when a file was changed.
func (l *Link) SetTime(ctx context.Context, path string, mtime int64, x *remote.Expect) (*remote.Entry, error) {
	r, t, err := l.now()
	if err != nil {
		return nil, err
	}
	if err := l.mayChange(t, path, vfs.ChangeWrite); err != nil {
		return nil, err
	}
	return r.SetTime(ctx, path, mtime, x)
}

// Mkdir makes a folder.
func (l *Link) Mkdir(ctx context.Context, path string) error {
	r, t, err := l.now()
	if err != nil {
		return err
	}
	if err := l.mayChange(t, path, vfs.ChangeWrite); err != nil {
		return err
	}
	if t.Rules.Only(path) {
		return &remote.Error{Code: remote.CodeExists, Message: "It is there."} // as Stat says
	}
	return r.Mkdir(ctx, path)
}

// Remove deletes a file or an empty folder.
func (l *Link) Remove(ctx context.Context, path string, dir bool) error {
	r, t, err := l.now()
	if err != nil {
		return err
	}
	if err := l.mayChange(t, path, vfs.ChangeRemove); err != nil {
		return err
	}
	return r.Remove(ctx, path, dir)
}

// RemoveIf deletes a file that is as expected.
func (l *Link) RemoveIf(ctx context.Context, path string, x *remote.Expect) error {
	r, t, err := l.now()
	if err != nil {
		return err
	}
	if err := l.mayChange(t, path, vfs.ChangeRemove); err != nil {
		return err
	}
	return r.RemoveIf(ctx, path, x)
}

// Rename moves a file or folder: the person has to be allowed to change both places.
func (l *Link) Rename(ctx context.Context, from, to string, replace bool, x *remote.Expect) (*remote.Entry, error) {
	r, t, err := l.now()
	if err != nil {
		return nil, err
	}
	if err := cmpErr(l.mayChange(t, from, vfs.ChangeRename), l.mayChange(t, to, vfs.ChangeRename)); err != nil {
		return nil, err
	}
	return r.Rename(ctx, from, to, replace, x)
}

// Space is the free space of the cache's disk.
func (l *Link) Space(ctx context.Context) (total, free int64, err error) {
	r, _, err := l.now()
	if err != nil {
		return 0, 0, err
	}
	return r.Space(ctx)
}

// WaitConnected waits until there is a token. The bucket isn't asked: the person may not list all of it.
func (l *Link) WaitConnected(ctx context.Context) error {
	for {
		s, changed := l.State()
		if s.Phase == remote.Connected {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Transferred returns the bytes uploaded and downloaded.
func (l *Link) Transferred() (up, down int64) {
	r, _, err := l.now()
	if err != nil {
		return 0, 0
	}
	return r.Transferred()
}

func cmpErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func sentence(s string) string {
	if s != "" && !strings.HasSuffix(s, ".") {
		s += "."
	}
	if s != "" {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	return s
}
