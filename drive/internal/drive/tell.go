//go:build linux || windows

package drive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/secret"
)

// The kinds of notices that are of the drive, not of a file.
const (
	noticeStart = "start" // it couldn't be mounted when nobody was there
	noticeKept  = "kept"  // it ended before all was saved
	noticeEnded = "ended" // shared storage: an administrator ended the session, or the access ended
)

// notifying are the messages that are on their way to the screen.
var notifying sync.WaitGroup

// watch tells the person what the drive needs, as nobody else does when it runs alone: once for each time it breaks off.
func (m *mounted) watch(ctx context.Context) {
	t := m.times()
	var off, stopped time.Time // since when
	var toldStop, toldWait bool
	for {
		s, changed := m.client.State()
		if s.Phase == remote.Connected {
			off, stopped, toldStop, toldWait = time.Time{}, time.Time{}, false, false
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return
			}
		}
		if off.IsZero() {
			off = time.Now()
		}
		if s.Phase != remote.Stopped {
			stopped = time.Time{}
		} else if stopped.IsZero() {
			stopped = time.Now()
		}
		st := m.status()
		switch {
		case !toldStop && !stopped.IsZero() && time.Since(stopped) >= t.stopped: // a new token may have helped
			toldStop, toldWait = true, st.UnsavedFiles > 0
			m.tell(m.needs(st))
		case !toldWait && st.UnsavedFiles > 0 && time.Since(off) >= t.waiting:
			toldWait = true
			m.tell(fmt.Sprintf("%s of the drive %s can't be saved %s now, as the drive isn't connected. Nothing is lost: what isn't saved stays on this computer until then.",
				files(st.UnsavedFiles), m.spec.Mount, m.spec.store()))
		}
		select {
		case <-changed:
		case <-time.After(min(t.stopped, t.waiting) / 2):
		case <-ctx.Done():
			return
		}
	}
}

func (m *mounted) needs(st *Status) string {
	text := fmt.Sprintf("The drive %s isn't connected: %s", m.spec.Mount, sentence(st.Error))
	if !st.Mounted && !st.Ended {
		text = fmt.Sprintf("The drive %s isn't mapped yet: %s", m.spec.Mount, sentence(st.Error))
	}
	if st.UnsavedFiles > 0 {
		text += fmt.Sprintf(" %s can't be saved until then. Nothing is lost: what isn't saved stays on this computer.", files(st.UnsavedFiles))
	}
	return text + fmt.Sprintf(" To connect it: procy mount %s %s", m.spec.Source, m.spec.Mount)
}

func (m *mounted) tell(text string) {
	m.log.Info("told", "text", text)
	notifyUser(remote.Plain(text))
}

type waits struct {
	stopped time.Duration // before a person hears that the drive waits for them
	waiting time.Duration // and that files wait
	eject   time.Duration // the same after the drive was unmounted with the tools of the system
	last    time.Duration // for saves after that
}

func (m *mounted) times() waits {
	if m.o.Quick {
		return waits{100 * time.Millisecond, 300 * time.Millisecond, 100 * time.Millisecond, 10 * time.Second}
	}
	return waits{5 * time.Second, 5 * time.Minute, 3 * time.Second, 10 * time.Minute}
}

// kept says what stays on this computer, for a drive that ends without a command that says it.
func (m *mounted) kept() {
	if n, _ := m.v.Cache().Unsaved(); n > 0 {
		m.notice(cache.Notice{Kind: noticeKept, Path: files(n), At: time.Now()})
	}
}

// endedHere says that shared storage ended for this computer, and where what wasn't saved is kept.
func (m *mounted) endedHere(own string) {
	s, _ := m.client.State()
	err := s.Err
	if err == nil {
		err = errors.New("shared storage ended for this computer")
	}
	m.set(func() { m.failed = err })
	text := sentence(err.Error())
	if n, _ := m.v.Cache().Unsaved(); n > 0 {
		text += fmt.Sprintf(" What wasn't saved in shared storage (%s) is kept on this computer, in %s. It is saved when shared storage is mounted again, if you may still change it.",
			files(n), own)
	}
	n := cache.Notice{Kind: noticeEnded, Path: m.spec.Mount, Err: text, At: time.Now()}
	addNotice(m.dir, n)
	notifyUser(Explain(n)) // at once, not with others later: the program ends
	m.log.Warn("shared storage ended", "why", text)
}

// startFailed tells why a drive can't be mounted that nobody waits for. systemd tries again all the time, so what was told
// is noted.
func startFailed(dir string, spec *Spec, err error) {
	n := cache.Notice{Kind: noticeStart, Path: spec.Mount, Err: err.Error(), At: time.Now()}
	text := Explain(n)
	path := filepath.Join(dir, "told")
	if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) < 12*time.Hour {
		if b, err := os.ReadFile(path); err == nil && string(b) == text { //nolint:gosec // G304: our own folder
			return
		}
	}
	_ = secret.WritePlain(path, []byte(text))
	addNotice(dir, n)
	notifyUser(text)
}

func files(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

var errEjected = errors.New("the drive was unmapped with the tools of the system, and its program is still saving files")

// ejected goes on saving after the drive was unmounted with the tools of the system.
func (m *mounted) ejected(ctx context.Context) {
	m.set(func() { m.isOn, m.ended = false, true })
	if n, _ := m.v.Cache().Unsaved(); n == 0 {
		return
	}
	t := m.times()
	flush, stop := context.WithTimeout(ctx, t.last)
	defer stop()
	over := make(chan error, 1)
	go func() { over <- m.v.Cache().Flush(flush) }()
	tell := time.After(t.eject)
	for {
		select {
		case err := <-over:
			m.log.Info("the last saves", "err", err)
			if ctx.Err() != nil {
				m.lastSaves(context.WithoutCancel(ctx), 5*time.Second)
			}
			m.kept()
			return
		case <-tell:
			n, _ := m.v.Cache().Unsaved()
			m.tell(fmt.Sprintf("The drive %s was unmapped, but %s can't be saved %s yet. Leave this computer on for a while, or map the drive again later. Nothing is lost: what isn't saved stays on this computer until then.",
				m.spec.Mount, files(n), m.spec.store()))
		case e := <-m.wantEnd:
			now, err := m.flush(e)
			if err != nil {
				e.done <- err
				continue
			}
			e.done <- nil
			if now != nil {
				now.done <- nil
			}
			return
		}
	}
}
