//go:build linux || windows

package drive

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/address"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// bench is a server and a computer whose drives are mounted nowhere, so that these tests run everywhere.
type bench struct {
	t    *testing.T
	s    *fakeserver.Server
	api  *fakeserver.API
	key  string
	spec *Spec
	v    chan *vfs.VFS
	busy error
	gone chan error
}

func setup(t *testing.T) *bench {
	for _, name := range []string{"PROCY_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE", "PROCY_ORG", "DISPLAY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := os.MkdirTemp("", "procy") // t.TempDir has the name of the test, and Windows takes no socket with a long path
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("PROCY_DRIVES_DIR", dir)
	b := &bench{t: t, s: fakeserver.New(t), v: make(chan *vfs.VFS, 1), gone: make(chan error, 1)}
	b.api = b.s.API()
	_, err = auth.SaveSession(&auth.Session{Host: b.s.URL, Token: "session", Org: "o1", Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	src, err := address.Parse("nas:/data")
	require.NoError(t, err)
	b.spec = &Spec{Auth: auth.Auth{Host: b.s.URL, From: auth.FromSession, Org: "o1"}, User: "user", DeviceID: "c1", Mount: "here"}
	b.spec.SetSource(src)
	b.key = b.spec.Key()
	require.NoError(t, b.spec.Save())
	mountFS = func(v *vfs.VFS, _ *Spec, _ bool) (<-chan error, func() error, error) {
		b.v <- v
		return b.gone, func() error { return b.busy }, nil
	}
	t.Cleanup(func() { mountFS = mount })
	return b
}

func (b *bench) run(attended bool) (over <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	c := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c <- Run(ctx, b.key, RunOptions{Attended: attended, Log: io.Discard, Quick: true})
	}()
	b.t.Cleanup(func() { cancel(); wg.Wait() })
	return c
}

// write saves a.txt. If offline is set, the server goes while the file is open.
func (b *bench) write(v *vfs.VFS, offline bool) {
	b.t.Helper()
	h, err := v.Root().Create(b.t.Context(), "a.txt", vfs.Mode{Write: true})
	require.NoError(b.t, err)
	if offline {
		b.s.Down(true)
	}
	_, err = h.WriteAt(b.t.Context(), []byte("one"), 0)
	require.NoError(b.t, err)
	h.Close()
}

type person struct {
	typed remote.Typed
	err   error
	told  []string
	asked int
}

func (p *person) SignIn(context.Context, remote.SignIn) (remote.Typed, error) {
	p.asked++
	return p.typed, p.err
}
func (p *person) Prompt(_ context.Context, q remote.Prompt) ([]string, error) {
	if q.CanSkip {
		return nil, nil
	}
	return []string{"123"}, nil
}
func (p *person) HostKey(context.Context, remote.HostKey) (bool, error) { return true, nil }
func (p *person) Tell(s string)                                         { p.told = append(p.told, s) }

func (b *bench) askPassword(right string) {
	b.s.SignIn = func(c *fakeserver.Conn, o fakeserver.Open) error {
		for o.Password != right {
			_ = c.JSON(map[string]any{"type": "auth_required", "username": "user", "reason": "none_saved"})
			if c.Receive(&o) != nil {
				return errors.New("gone")
			}
		}
		return nil
	}
}

func TestMountAndUnmount(t *testing.T) {
	b := setup(t)
	b.askPassword("secret")
	over := b.run(true)
	p := &person{typed: remote.Typed{Username: "user", Password: "secret"}}
	require.NoError(t, Attach(t.Context(), b.key, p))
	require.Equal(t, 1, p.asked)
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.Equal(t, remote.Connected, st.State)
	require.True(t, st.Mounted)
	require.ErrorIs(t, Run(t.Context(), b.key, RunOptions{Log: io.Discard}), ErrMounted)
	require.ErrorContains(t, Forget(b.key), "still mounted")
	require.NoError(t, Attach(t.Context(), b.key, p)) // at once, as it is connected

	// Unmounting waits for what isn't saved yet.
	v := <-b.v
	b.write(v, true)
	told := make(chan *Status, 100)
	done := make(chan error, 1)
	go func() { done <- Unmount(t.Context(), b.key, false, func(s *Status) { told <- s }) }()
	require.Equal(t, 1, (<-told).UnsavedFiles)
	b.s.Down(false)
	require.NoError(t, <-done)
	require.NoError(t, <-over)
	data, _ := b.s.Storage.Read("a.txt")
	require.Equal(t, "one", data)

	all, err := All()
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.False(t, all[0].Running)
	require.Zero(t, all[0].Left)
	require.NoError(t, Forget(b.key))
	all, err = All()
	require.NoError(t, err)
	require.Empty(t, all)

	dir, _ := Dir(b.key)
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// What wasn't saved when the drive ended is saved when it is mounted again.
func TestUnsavedIsKept(t *testing.T) {
	b := setup(t)
	over := b.run(false)
	v := <-b.v
	b.write(v, true)
	require.NoError(t, Unmount(t.Context(), b.key, true, func(*Status) {}))
	require.NoError(t, <-over)
	all, err := All()
	require.NoError(t, err)
	require.Equal(t, 1, all[0].Left)
	require.ErrorContains(t, Forget(b.key), "1 file not saved")

	b.s.Down(false)
	b.run(false)
	require.NoError(t, Attach(t.Context(), b.key, &person{}))
	require.Eventually(t, func() bool { data, _ := b.s.Storage.Read("a.txt"); return data == "one" }, 5*time.Second, 10*time.Millisecond)
}

func TestProgramStillUsesIt(t *testing.T) {
	b := setup(t)
	b.run(false)
	b.busy = errors.New("busy")
	<-b.v
	require.ErrorContains(t, Unmount(t.Context(), b.key, false, func(*Status) {}), "still uses the drive")
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.True(t, st.Mounted)
}

func TestSystemUnmounts(t *testing.T) {
	b := setup(t)
	over := b.run(false)
	b.write(<-b.v, false)
	b.gone <- nil
	require.NoError(t, <-over)
	data, _ := b.s.Storage.Read("a.txt")
	require.Equal(t, "one", data)
}

// With a person waiting for it, a drive that can't be mounted ends with the reason.
func TestCantBeMounted(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		b := setup(t)
		b.s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
			_ = c.JSON(map[string]string{"type": "error", "code": "path_not_found", "message": "There is no folder /data."})
			return errors.New("over")
		}
		over := b.run(true)
		require.ErrorContains(t, Attach(t.Context(), b.key, &person{}), "There is no folder /data.")
		require.Error(t, <-over)
	})
	t.Run("device refuses", func(t *testing.T) {
		const why = "nas doesn't accept connections made by the Procy server (its [connections] accept_from_server setting)."
		for _, code := range []string{"device_refuses", "ERR_CODE_DEVICE_REFUSES_SERVER"} {
			b := setup(t)
			b.s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
				_ = c.JSON(map[string]string{"type": "error", "code": code, "message": why})
				return errors.New("over")
			}
			over := b.run(true)
			err := Attach(t.Context(), b.key, &person{})
			var refused *remote.ConnectError
			require.ErrorAs(t, err, &refused, "the command gets the code too")
			require.Equal(t, code, refused.Code)
			require.Equal(t, why, err.Error())
			require.Error(t, <-over)
			require.Equal(t, int64(0), b.s.Opened.Load())
		}
	})
	t.Run("nobody types", func(t *testing.T) {
		b := setup(t)
		b.askPassword("secret")
		over := b.run(true)
		require.ErrorIs(t, Attach(t.Context(), b.key, &person{err: remote.ErrNobody}), remote.ErrNobody)
		require.Error(t, <-over)
	})
	t.Run("signed out", func(t *testing.T) {
		b := setup(t)
		b.api.Change(func() { b.api.Tokens = nil })
		over := b.run(true)
		require.ErrorContains(t, Attach(t.Context(), b.key, &person{}), "procy login")
		require.Error(t, <-over)
	})
	t.Run("cancelled", func(t *testing.T) {
		b := setup(t)
		b.s.SignIn = func(*fakeserver.Conn, fakeserver.Open) error { time.Sleep(time.Second); return nil }
		b.run(true)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, Attach(ctx, b.key, &person{}), context.DeadlineExceeded)
		require.NoError(t, Unmount(t.Context(), b.key, true, func(*Status) {}))
	})
}

// At the sign-in to the computer nobody is asked: the drive waits for the network, and for a command to attach.
func TestAtLogin(t *testing.T) {
	b := setup(t)
	b.askPassword("secret")
	b.s.Down(true)
	b.run(false)
	time.Sleep(100 * time.Millisecond)
	b.s.Down(false)
	require.Eventually(t, func() bool {
		st, err := Ask(b.key)
		return err == nil && st.State == remote.Stopped && st.Error != ""
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, Attach(t.Context(), b.key, &person{typed: remote.Typed{Username: "user", Password: "secret"}}))
	<-b.v

	// A session that ended: the drive comes back after the next procy login.
	b.api.Change(func() { b.api.Tokens = nil })
	b.s.Cut()
	require.Eventually(t, func() bool {
		st, err := Ask(b.key)
		return err == nil && st.State == remote.Stopped && strings.Contains(st.Error, "procy login")
	}, 10*time.Second, 10*time.Millisecond)
	b.api.Change(func() { b.api.Tokens = map[string]string{"session": "o1"} })
	require.NoError(t, Attach(t.Context(), b.key, &person{}))
}

func TestUnmountBeforeItConnects(t *testing.T) {
	b := setup(t)
	b.s.Down(true)
	over := b.run(false)
	require.Eventually(t, func() bool { _, err := Ask(b.key); return err == nil }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, Unmount(t.Context(), b.key, false, func(*Status) {}))
	require.NoError(t, <-over)
}

func TestNoSecretInFiles(t *testing.T) {
	b := setup(t)
	b.askPassword("hunter2")
	b.spec.Auth = auth.Auth{Host: b.s.URL, From: auth.FromToken}
	b.api.Change(func() { b.api.Tokens["env-token"] = "o1" })
	b.key = b.spec.Key()
	require.NoError(t, b.spec.Save())
	log, err := OpenLog(b.key)
	require.NoError(t, err)
	defer log.Close() //nolint:errcheck // a test
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan error, 1)
	go func() {
		over <- Run(ctx, b.key, RunOptions{Attended: true, Secret: "env-token", Log: log, Quick: true})
	}()
	require.NoError(t, Attach(t.Context(), b.key, &person{typed: remote.Typed{Username: "user", Password: "hunter2"}}))
	b.write(<-b.v, false)
	require.NoError(t, b.spec.Save())
	cancel()
	require.NoError(t, <-over)
	base, _ := Base()
	found := 0
	require.NoError(t, filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		found++
		data, err := os.ReadFile(path) //nolint:gosec // G304: a test
		if strings.Contains(string(data), "hunter2") || strings.Contains(string(data), "env-token") {
			t.Errorf("%s has a secret", path)
		}
		return err
	}))
	require.Greater(t, found, 2)
}

func TestManyNotices(t *testing.T) {
	var told []string
	var mu sync.Mutex
	notifyUser, noticePause = func(s string) { mu.Lock(); told = append(told, s); mu.Unlock() }, time.Second
	t.Cleanup(func() { notifyUser, noticePause = notify, 15*time.Second })
	m := &mounted{spec: &Spec{Mount: "P:"}, dir: t.TempDir(), log: slog.New(slog.DiscardHandler), more: -1}
	for range 100 {
		m.notice(cache.Notice{Kind: cache.NoticeConflict, Path: "a", Copy: "b"})
	}
	require.Eventually(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.more == -1 }, 20*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "a was changed by somebody else too. Your version is in b.", told[0])
	require.Contains(t, told[1], "There is more to know about the files of P: (")
	require.Less(t, len(told), 10)
	require.Len(t, readNotices(m.dir), maxNotices)
}

func TestNoPlaceForADriveYet(t *testing.T) {
	b := setup(t)
	var tries atomic.Int64
	b.s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
		if tries.Add(1) < 4 {
			_ = c.JSON(map[string]string{"type": "error", "code": "too_many_sessions", "message": "You have too many open drives."})
			return errors.New("full")
		}
		return nil
	}
	b.run(true)
	p := &person{}
	require.NoError(t, Attach(t.Context(), b.key, p))
	require.Len(t, p.told, 1)

	fullFor = 0
	t.Cleanup(func() { fullFor = 45 * time.Second })
	b = setup(t)
	b.s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
		_ = c.JSON(map[string]string{"type": "error", "code": "too_many_sessions", "message": "You have too many open drives."})
		return errors.New("full")
	}
	over := b.run(true)
	require.ErrorContains(t, Attach(t.Context(), b.key, &person{}), "too many open drives")
	require.Error(t, <-over)
}
