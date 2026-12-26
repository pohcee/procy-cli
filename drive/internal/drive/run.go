//go:build linux || windows

package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-server/share/storage/gcs"

	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/shared"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// RunOptions are for Run.
type RunOptions struct {
	// Attended: a command is about to attach, and the program ends if the drive can't be mounted at once. Else it tries on,
	// and waits for a person if it needs one.
	Attended bool
	Secret   string // from the environment of the command
	App      string
	Log      io.Writer
	Quick    bool // for tests
}

// ErrMounted says that another program runs the drive already.
var ErrMounted = errors.New("the drive is mounted already")

var errUnmounted = errors.New("the drive was unmounted before it was connected")

// For tests.
var (
	mountFS     = mount
	notifyUser  = notify
	noticePause = 15 * time.Second
	fullFor     = 45 * time.Second
	// sharedClient are options of the bucket's client of shared storage: tests point it at a fake bucket.
	sharedClient gcs.Options
)

// link is how a drive reaches its files: remote.Client for a folder of a device, shared.Link for shared storage.
type link interface {
	vfs.Remote
	Run(ctx context.Context)
	State() (remote.State, <-chan struct{})
	Retry(asker remote.Asker)
	SetUnsaved(files int, bytes int64)
}

// ender is a link that may end for good (shared storage: an administrator ended the session).
type ender interface{ Ended() <-chan struct{} }

// writeChecker is a link that refuses some changes at once (shared storage: folders that may only be read).
type writeChecker interface {
	WriteCheck(path string, c vfs.Change) error
}

// noter is a client that says how it is while connected, such as shared storage that is full.
type noter interface{ Note() string }

type mounted struct {
	spec   *Spec
	dir    string
	o      RunOptions
	log    *slog.Logger
	client link

	mu      sync.Mutex
	v       *vfs.VFS
	info    remote.Info
	account *string // that signed in first; another one would be another drive
	others  []AccountLeft
	isOn    bool // it is mounted
	ended   bool // it was, and only its last saves go on
	failed  error
	more    int // notices since the last message to the person; -1 if the next one is to be shown at once
	changed chan struct{}
	asker   chan *relay // the first command that attaches
	wantEnd chan *ending
}

type ending struct {
	now  bool
	tell func(*Status)
	ctx  context.Context // of the command that asked
	done chan error
}

// Run mounts a drive and serves it until it is unmounted or ctx ends.
func Run(ctx context.Context, key string, o RunOptions) (err error) {
	defer notifying.Wait()
	spec, err := Load(key)
	if err != nil {
		return err
	}
	dir, err := Dir(key)
	if err != nil {
		return err
	}
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	if unlock == nil {
		return ErrMounted
	}
	defer unlock()
	if !o.Attended {
		defer func() {
			if err != nil && ctx.Err() == nil {
				startFailed(dir, spec, err)
			}
		}()
	}
	spec.Auth.Secret = o.Secret
	m := &mounted{
		spec: spec, dir: dir, o: o, log: slog.New(slog.NewTextHandler(o.Log, nil)),
		changed: make(chan struct{}), asker: make(chan *relay, 1), wantEnd: make(chan *ending), more: -1,
	}
	l, err := listen(dir)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	go m.accept(running, l)

	if err = m.run(running); errors.Is(err, errUnmounted) {
		return nil
	}
	if err != nil {
		m.log.Error("the drive ends", "err", err)
		m.set(func() { m.failed = err })
		time.Sleep(200 * time.Millisecond) // for the command to hear it
	}
	return err
}

func (m *mounted) set(do func()) {
	m.mu.Lock()
	do()
	close(m.changed)
	m.changed = make(chan struct{})
	m.mu.Unlock()
}

func (m *mounted) run(ctx context.Context) error {
	var first remote.Asker
	if m.o.Attended {
		select {
		case r := <-m.asker:
			first = r
		case <-time.After(30 * time.Second):
			return errors.New("nobody waits for the drive")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	client := m.newLink(first)
	m.mu.Lock()
	m.client = client
	m.mu.Unlock()
	clientCtx, stopClient := context.WithCancel(context.WithoutCancel(ctx))
	over := make(chan struct{})
	go func() { client.Run(clientCtx); close(over) }()
	defer func() { stopClient(); <-over }()
	go m.watchSignIn(clientCtx)
	if !m.o.Attended {
		go m.watch(clientCtx)
	}

	info, err := m.firstConnection(ctx, first)
	if err != nil {
		return err
	}
	if m.o.Attended {
		go m.watch(clientCtx)
	}
	return m.serve(ctx, info)
}

// newLink makes the link of the drive.
func (m *mounted) newLink(first remote.Asker) link {
	if m.spec.Shared() {
		return shared.New(shared.Options{
			Server: func(ctx context.Context) (*api.Server, error) {
				h, err := m.header(ctx)
				return &api.Server{Host: m.spec.Auth.Host, Header: h}, err
			},
			Computer: m.spec.Target.Computer, Mount: m.spec.Mount, ReadOnly: m.spec.Target.ReadOnly, Check: m.check,
			Client: sharedClient, CacheDir: m.dir, Log: m.log, Quick: m.o.Quick,
		})
	}
	t := m.spec.Target
	t.ClientID, t.App = m.spec.DeviceID, m.o.App
	t.MountedAs = m.spec.Mount
	o := remote.Options{
		URL: api.Socket(m.spec.Auth.Host), Target: t, Header: m.header, Asker: first, Log: m.log, Check: m.check,
	}
	if m.o.Quick {
		o = o.Quick()
	}
	return remote.New(o)
}

// linkEnded is closed when the link ended for good; nil if it can't.
func (m *mounted) linkEnded() <-chan struct{} {
	if e, ok := m.client.(ender); ok {
		return e.Ended()
	}
	return nil
}

// check refuses a connection as another account than before, for example after the saved password was replaced: what isn't
// saved would go to that one's files.
func (m *mounted) check(info *remote.Info) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.account == nil {
		m.account = &info.Account
		return nil
	}
	kind := m.spec.Target.Kind
	if sameAccount(kind, *m.account) == sameAccount(kind, info.Account) {
		return nil
	}
	return &remote.ConnectError{Code: "other_account", Stop: true, Message: fmt.Sprintf(
		"It was signed in as %s, and now the device has %s. To go on as that one, unmap the drive and map it again.",
		remote.Plain(*m.account), remote.Plain(info.Account))}
}

func (m *mounted) header(ctx context.Context) (http.Header, error) {
	h, err := m.spec.Auth.Header(ctx)
	if errors.Is(err, auth.ErrSignedOut) {
		return nil, &remote.ConnectError{Code: remote.CodeUnauthorized, Message: "Your session is over. Run: procy login", Stop: true}
	}
	return h, err
}

// firstConnection waits until the drive can be mounted.
func (m *mounted) firstConnection(ctx context.Context, asker remote.Asker) (*remote.Info, error) {
	begin, told := time.Now(), false
	for {
		s, changed := m.client.State()
		if s.Phase == remote.Connected {
			return &s.Info, nil
		}
		var refused *remote.ConnectError
		full := errors.As(s.Err, &refused) && (refused.Code == "too_many_sessions" || refused.Code == "server_busy")
		if full && !told && asker != nil {
			told = true
			asker.Tell("There is no free place for a drive now. Trying again for a moment…")
		}
		// A drive that has just ended keeps its place on the server for half a minute.
		if m.o.Attended && (!full || time.Since(begin) > fullFor) && (s.Phase == remote.Waiting || s.Phase == remote.Stopped) && s.Err != nil {
			if errors.As(s.Err, &refused) && refused.Code == remote.CodeUnauthorized && m.spec.Auth.Refused() {
				m.client.Retry(nil) // with a new token
			} else {
				return nil, m.words(s.Err)
			}
		}
		select {
		case <-changed:
		case <-m.linkEnded():
			s, _ := m.client.State()
			return nil, s.Err
		case e := <-m.wantEnd:
			e.done <- nil
			return nil, errUnmounted
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// words returns an error as a person should read it.
func (m *mounted) words(err error) error {
	var refused *remote.ConnectError
	if errors.As(err, &refused) && refused.Code == remote.CodeUnauthorized {
		return m.spec.Auth.Why()
	}
	return err
}

// watchSignIn connects again after a new procy login.
func (m *mounted) watchSignIn(ctx context.Context) {
	for {
		s, changed := m.client.State()
		var refused *remote.ConnectError
		if s.Phase != remote.Stopped || !errors.As(s.Err, &refused) || refused.Code != remote.CodeUnauthorized {
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return
			}
		}
		was := auth.SessionTime()
		again := m.spec.Auth.Refused()
		for !again {
			select {
			case <-changed:
				again = true
			case <-time.After(10 * time.Second):
				again = !auth.SessionTime().Equal(was)
			case <-ctx.Done():
				return
			}
		}
		m.client.Retry(nil)
		select {
		case <-changed:
		case <-time.After(time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func (m *mounted) serve(ctx context.Context, info *remote.Info) error {
	step := 100 * time.Nanosecond
	if m.spec.Target.Kind == remote.KindSFTP || m.spec.Shared() {
		step = time.Second // they have no finer ones
	}
	computer, _ := os.Hostname()
	readOnly := info.ReadOnly || m.spec.Target.ReadOnly
	own, err := openCache(m.spec.Key(), m.spec, info.Account)
	if err != nil {
		return fmt.Errorf("the folder for unsaved files can't be used: %w", err)
	}
	others, _ := leftIn(m.dir, filepath.Base(own))
	settings := MountSettings()
	if m.spec.CacheMax > 0 {
		settings.MaxSize = m.spec.CacheMax
	}
	var check func(string, vfs.Change) error
	if c, ok := m.client.(writeChecker); ok {
		check = c.WriteCheck
	}
	o := settings.Options(vfs.Options{
		Cache: cache.Options{
			Dir: own, Computer: computer, FoldCase: !info.CaseSensitive, TimeStep: step,
			Unsaved: m.client.SetUnsaved, Notice: m.notice,
		},
		FoldLookup: foldLookup, WindowsNames: m.spec.Target.Kind == remote.KindSMB, ReadOnly: readOnly, WriteCheck: check,
		Log: m.log,
	})
	if m.o.Quick {
		o.Cache.SaveAfter, o.Patience = 20*time.Millisecond, 500*time.Millisecond
		if m.spec.Shared() {
			o.Cache.Retry = 50 * time.Millisecond
		}
	}
	v, err := vfs.New(m.client, o)
	if err != nil {
		return fmt.Errorf("the folder for unsaved files can't be used: %w", err)
	}
	defer func() {
		v.Close()
		cache.DeleteClean(own)
	}()
	gone, unmount, err := mountFS(v, m.spec, readOnly)
	if err != nil {
		return err
	}
	m.log.Info("mounted", "at", m.spec.Mount)
	_ = os.Remove(filepath.Join(m.dir, "told"))
	m.set(func() { m.v, m.info, m.others, m.isOn = v, *info, others, true })
	defer m.cleanUp()
	for {
		select {
		case <-m.linkEnded(): // shared storage: no more access, so nothing can be saved any more
			if err := unmount(); err != nil {
				m.log.Warn("unmount", "err", err)
				forceUnmount(m.spec.Mount)
			}
			m.set(func() { m.isOn = false })
			m.endedHere(own)
			return nil
		case err := <-gone: // with the tools of the system
			m.log.Info("unmounted", "err", err)
			m.ejected(ctx)
			return nil
		case e := <-m.wantEnd:
			now, err := m.end(e, unmount)
			e.done <- err
			if now != nil {
				now.done <- err
			}
			if err == nil {
				return nil
			}
		case <-ctx.Done():
			m.lastSaves(context.Background(), 5*time.Second)
			if err := unmount(); err != nil {
				m.log.Warn("unmount", "err", err)
				forceUnmount(m.spec.Mount)
			}
			m.set(func() { m.isOn = false })
			m.kept()
			return nil
		}
	}
}

func (m *mounted) cleanUp() {
	if m.spec.Made {
		_ = os.Remove(m.spec.Mount) // only if it is empty
	}
}

func (m *mounted) lastSaves(ctx context.Context, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	_ = m.v.Cache().Flush(ctx)
}

// flush waits until all is saved, for a command. Another one may come meanwhile, and say that it shouldn't: that is
// returned.
func (m *mounted) flush(e *ending) (now *ending, _ error) {
	if e.now {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	over := make(chan error, 1)
	go func() { over <- m.v.Cache().Flush(ctx) }()
	tick := time.NewTicker(700 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-over:
			if errors.Is(err, cache.ErrRefused) {
				// Waiting doesn't save them (the person may only read their folder now): they stay on this computer, and
				// the command says so.
				n, _ := m.v.Cache().Unsaved()
				m.log.Warn("files that are refused aren't waited for", "files", n)
				return nil, nil
			}
			return nil, err
		case <-tick.C:
			e.tell(m.status())
		case other := <-m.wantEnd:
			if other.now {
				return other, nil
			}
			other.done <- errors.New("another command waits for the last saves of this drive already")
		}
	}
}

func (m *mounted) end(e *ending, unmount func() error) (now *ending, _ error) {
	now, err := m.flush(e)
	if err != nil {
		return nil, err
	}
	if err := unmount(); err != nil {
		m.log.Warn("unmount", "err", err)
		return now, errors.New("a program still uses the drive. Close it, and what it has open there, and try again")
	}
	m.set(func() { m.isOn = false })
	if now == nil { // what was written in the meantime
		now, _ = m.flush(e)
	}
	return now, nil
}

func (m *mounted) notice(n cache.Notice) {
	m.log.Warn("notice", "kind", n.Kind)
	addNotice(m.dir, n)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.more >= 0 {
		m.more++
		return
	}
	m.more = 0
	notifyUser(Explain(n))
	time.AfterFunc(noticePause, m.moreNotices)
}

// moreNotices makes one message of all those that came meanwhile, as a hundred windows help nobody.
func (m *mounted) moreNotices() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.more == 0 {
		m.more = -1
		return
	}
	notifyUser(fmt.Sprintf("There is more to know about the files of %s (%d messages). To see it, run: procy mounts", m.spec.Mount, m.more))
	m.more = 0
	time.AfterFunc(noticePause, m.moreNotices)
}

func (m *mounted) status() *Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &Status{State: remote.Connecting, PID: os.Getpid(), Mounted: m.isOn, Ended: m.ended, Others: m.others}
	if m.client != nil {
		s, _ := m.client.State()
		st.State = s.Phase
		st.ReadOnly, st.Encrypted = s.Info.ReadOnly, s.Info.Encrypted
		if s.Err != nil && s.Phase != remote.Connected {
			st.Error = remote.Plain(m.words(s.Err).Error())
		}
		if n, ok := m.client.(noter); ok && s.Phase == remote.Connected {
			st.Note = n.Note()
		}
	}
	if m.v != nil {
		st.UnsavedFiles, st.UnsavedBytes = m.v.Cache().Unsaved()
		st.Pending = m.v.Cache().Pending()
		st.Pending = st.Pending[:min(len(st.Pending), 10)]
	}
	return st
}

func (m *mounted) accept(ctx context.Context, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go m.talk(ctx, newLine(c))
	}
}

func (m *mounted) talk(ctx context.Context, l *line) {
	defer func() { _ = l.c.Close() }()
	_ = l.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var r request
	if l.dec.Decode(&r) != nil {
		return
	}
	_ = l.c.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	switch r.Ask {
	case askStatus:
		_ = l.send(message{Type: typeStatus, Status: m.status()})
	case askAttach:
		m.attach(ctx, l)
	case askUnmount:
		go func() { // it sends nothing more, so this only notices when it goes
			var none message
			_ = l.dec.Decode(&none)
			cancel()
		}()
		e := &ending{now: r.Now, ctx: ctx, done: make(chan error, 1), tell: func(s *Status) {
			_ = l.send(message{Type: typeStatus, Status: s})
		}}
		select {
		case m.wantEnd <- e:
		case <-ctx.Done():
			return
		}
		if err := <-e.done; err != nil {
			_ = l.send(failed(err))
			return
		}
		_ = l.send(message{Type: typeDone})
	}
}

// attach lets a command answer questions until the drive is mounted and connected.
func (m *mounted) attach(ctx context.Context, l *line) {
	r := &relay{l: l, in: make(chan *message), end: make(chan struct{})}
	go func() {
		defer close(r.end)
		for {
			a := &message{}
			if l.dec.Decode(a) != nil {
				return
			}
			select {
			case r.in <- a:
			case <-time.After(time.Second): // nobody asked
			}
		}
	}()
	m.mu.Lock()
	client := m.client
	m.mu.Unlock()
	if client == nil {
		select {
		case m.asker <- r:
		default:
		}
	} else if s, _ := client.State(); s.Phase != remote.Connected {
		client.Retry(r)
	}
	tried := client == nil
	for {
		m.mu.Lock()
		changed, on, why := m.changed, m.isOn, m.failed
		if m.ended {
			why = errEjected
		}
		client = m.client
		m.mu.Unlock()
		if why != nil {
			_ = l.send(failed(why))
			return
		}
		var state <-chan struct{}
		if client != nil {
			s, c := client.State()
			state = c
			switch {
			case s.Phase == remote.Connected && on:
				_ = l.send(message{Type: typeDone})
				return
			case s.Phase == remote.Connecting:
				tried = true
			case on && tried && s.Err != nil: // of a drive that is there, so it goes on trying
				_ = l.send(failed(m.words(s.Err)))
				return
			}
		}
		select {
		case <-changed:
		case <-state:
			tried = true
		case <-r.end:
			return
		case <-ctx.Done():
			return
		}
	}
}
