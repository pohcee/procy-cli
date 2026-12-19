//go:build linux || windows

package drive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/address"
	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// screen is what a person was told.
type screen struct {
	mu   sync.Mutex
	told []string
}

func watchScreen(t *testing.T) *screen {
	s := &screen{}
	notifyUser = func(text string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.told = append(s.told, text)
	}
	t.Cleanup(func() { notifyUser = notify })
	return s
}

func (s *screen) has(t *testing.T, parts ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, text := range s.told {
			all := true
			for _, p := range parts {
				all = all && strings.Contains(text, p)
			}
			if all {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "%q", parts)
}

func (s *screen) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.told)
}

// saved waits until the device has a.txt.
func (b *bench) saved() {
	b.t.Helper()
	require.Eventually(b.t, func() bool { got, _ := b.s.Storage.Read("a.txt"); return got == "one" }, 5*time.Second, 10*time.Millisecond)
}

// Unmounted with the tools of the system, while files aren't saved.
func TestEject(t *testing.T) {
	soon := func(t *testing.T, do func(ctx context.Context) error) error {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		return do(ctx)
	}
	t.Run("unmount --now", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		over := b.run(false)
		b.write(<-b.v, true)
		b.gone <- nil
		told.has(t, "here was unmapped", "1 file")
		require.NoError(t, soon(t, func(ctx context.Context) error { return Unmount(ctx, b.key, true, func(*Status) {}) }))
		require.NoError(t, <-over)
		b.s.Down(false)
		b.run(false)
		b.saved()
	})
	t.Run("mount", func(t *testing.T) {
		watchScreen(t)
		b := setup(t)
		b.run(false)
		b.write(<-b.v, true)
		b.gone <- nil
		time.Sleep(200 * time.Millisecond)
		err := soon(t, func(ctx context.Context) error { return Attach(ctx, b.key, &person{}) })
		require.ErrorContains(t, err, "was unmapped")
	})
	t.Run("saved later", func(t *testing.T) {
		watchScreen(t)
		b := setup(t)
		over := b.run(false)
		b.write(<-b.v, true)
		b.gone <- nil
		time.Sleep(200 * time.Millisecond)
		b.s.Down(false)
		require.NoError(t, <-over)
		b.saved()
	})
	t.Run("the person signs out of the computer", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		over := make(chan error, 1)
		go func() { over <- Run(ctx, b.key, RunOptions{Log: t.Output(), Quick: true}) }()
		b.write(<-b.v, true)
		cancel()
		require.NoError(t, <-over)
		told.has(t, "1 file", "until the drive is mapped again")
		all, err := All()
		require.NoError(t, err)
		require.Equal(t, 1, all[0].Left)
	})
}

// A second command says that the first shouldn't wait any more.
func TestUnmountNowWhileOneWaits(t *testing.T) {
	b := setup(t)
	over := b.run(false)
	b.write(<-b.v, true)
	told, first := make(chan *Status, 100), make(chan error, 1)
	go func() { first <- Unmount(t.Context(), b.key, false, func(s *Status) { told <- s }) }()
	<-told
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	require.NoError(t, Unmount(ctx, b.key, true, func(*Status) {}))
	require.NoError(t, <-over)
	_ = <-first //nolint:staticcheck // it only has to end
}

// Nobody looks at a drive that went on alone, so it has to say what it needs. Once.
func TestTold(t *testing.T) {
	t.Run("the session is over", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		b.run(false)
		v := <-b.v
		b.api.Change(func() { b.api.Tokens = nil })
		b.s.Cut()
		told.has(t, "here isn't connected", "procy login")
		n := told.count()
		time.Sleep(500 * time.Millisecond)
		require.Equal(t, n, told.count())
		h, err := v.Root().Create(t.Context(), "a.txt", vfs.Mode{Write: true})
		if err == nil { // else the program hears it
			_, err = h.WriteAt(t.Context(), []byte("x"), 0)
			require.NoError(t, err)
			h.Close()
			told.has(t, "1 file", "can't be saved")
		}
	})
	t.Run("a password is needed at the sign-in to the computer", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		b.askPassword("secret")
		b.run(false)
		told.has(t, "here isn't mapped yet", "procy mount nas:/data here")
	})
	t.Run("access lost", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		b.run(false)
		<-b.v
		b.s.Exit("access_lost")
		told.has(t, "here isn't connected")
	})
	t.Run("the network is away for long", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		b.run(false)
		b.write(<-b.v, true)
		told.has(t, "1 file", "can't be saved")
		n := told.count()
		time.Sleep(500 * time.Millisecond)
		require.Equal(t, n, told.count())
	})
	t.Run("can't be mapped at the sign-in to the computer", func(t *testing.T) {
		told := watchScreen(t)
		b := setup(t)
		mountFS = func(*vfs.VFS, *Spec, bool) (<-chan error, func() error, error) {
			return nil, nil, errors.New("P: is in use already")
		}
		for range 3 { // as systemd does
			require.ErrorContains(t, <-b.run(false), "in use")
		}
		told.has(t, "here can't be mapped", "P: is in use already")
		require.Equal(t, 1, told.count())
		all, err := All()
		require.NoError(t, err)
		require.Len(t, all[0].Notices, 1)
	})
}

func signInAs(b *bench, account string) {
	b.s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error { c.Account = account; return nil }
}

// Home folders have the same name for all accounts. What one didn't save never goes to another's.
func TestOtherAccount(t *testing.T) {
	end := func(b *bench, over <-chan error) {
		require.NoError(t, Unmount(t.Context(), b.key, true, func(*Status) {}))
		require.NoError(t, <-over)
	}
	b := setup(t)
	signInAs(b, "maria")
	over := b.run(false)
	b.write(<-b.v, true)
	end(b, over)

	b.s.Down(false)
	signInAs(b, "bob")
	over = b.run(false)
	v := <-b.v
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, b.s.Storage.Names())
	_, err := v.Lookup(t.Context(), "a.txt")
	require.Error(t, err)
	all, err := All()
	require.NoError(t, err)
	require.Zero(t, all[0].Left)
	require.Equal(t, []AccountLeft{{"maria", 1}}, all[0].Others)
	end(b, over)
	all, err = All()
	require.NoError(t, err)
	require.Equal(t, 1, all[0].Left)
	require.ErrorContains(t, Forget(b.key), "1 file")

	signInAs(b, "maria")
	b.run(false)
	b.saved()
}

// As another account, also one that has to be given by name: that is another drive, which takes what it finds.
func TestOtherAccountByName(t *testing.T) {
	b := setup(t)
	signInAs(b, "maria")
	over := b.run(false)
	b.write(<-b.v, true)
	require.NoError(t, Unmount(t.Context(), b.key, true, func(*Status) {}))
	require.NoError(t, <-over)

	b.s.Down(false)
	b.spec.As = "maria"
	b.key = b.spec.Key()
	require.NoError(t, b.spec.Save())
	b.run(false)
	b.saved()
}

// The server signs in again after a break, perhaps with another saved password.
func TestAccountChangesMeanwhile(t *testing.T) {
	told := watchScreen(t)
	b := setup(t)
	signInAs(b, "maria")
	b.run(false)
	v := <-b.v
	signInAs(b, "bob")
	b.write(v, true)
	b.s.Down(false)
	told.has(t, "here isn't connected", "bob")
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, b.s.Storage.Names())
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.Equal(t, remote.Stopped, st.State)
}

// What is only there to be read again goes with the drive.
func TestNothingReadStays(t *testing.T) {
	b := setup(t)
	b.s.Storage.Write("secret.txt", "for her eyes only")
	over := b.run(false)
	v := <-b.v
	n, err := v.Lookup(t.Context(), "secret.txt")
	require.NoError(t, err)
	h, err := n.Open(t.Context(), vfs.Mode{})
	require.NoError(t, err)
	_, err = h.ReadAt(t.Context(), make([]byte, 17), 0)
	require.NoError(t, err)
	h.Close()
	require.NoError(t, Unmount(t.Context(), b.key, false, func(*Status) {}))
	require.NoError(t, <-over)
	dir, _ := Dir(b.key)
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // G304: a test
		require.NotContains(t, string(data), "her eyes", path)
		return err
	}))
}

// Somebody who asks whether the drive runs takes its lock for a moment.
func TestLockIsTakenForAMoment(t *testing.T) {
	b := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for ctx.Err() == nil {
			Running(b.key)
		}
	}()
	defer cancel()
	for range 5 {
		over := b.run(false)
		select {
		case err := <-over:
			t.Fatal(err)
		case <-b.v:
		}
		require.NoError(t, Unmount(t.Context(), b.key, true, func(*Status) {}))
		require.NoError(t, <-over)
	}
	require.NoError(t, Forget(b.key))
}

// A drive that can't be forgotten stays in the list.
func TestForgetInPart(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may delete all")
	}
	b := setup(t)
	dir, _ := Dir(b.key)
	stuck := filepath.Join(dir, "cache-of-somebody", "files")
	require.NoError(t, os.MkdirAll(filepath.Join(stuck, "x"), 0o700))
	if runtime.GOOS == "windows" { // nothing deletes a file that a program has open
		f, err := os.Create(filepath.Join(stuck, "x", "open"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
	} else {
		require.NoError(t, os.Chmod(stuck, 0o500))       //nolint:gosec // G302: a test
		t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) }) //nolint:gosec // G302: a test
	}
	require.Error(t, Forget(b.key))
	all, err := All()
	require.NoError(t, err)
	require.Len(t, all, 1)
}

func TestForgetWhatACrashLeft(t *testing.T) {
	b := setup(t)
	dir, _ := Dir(b.key)
	lost := filepath.Join(dir, "cache-1", "lost")
	require.NoError(t, os.MkdirAll(lost, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(lost, "a"), []byte("a"), 0o600))
	require.ErrorContains(t, Forget(b.key), lost)
}

func TestExplainIsPlain(t *testing.T) {
	for _, kind := range []string{cache.NoticeConflict, cache.NoticeOther, cache.NoticeRecovered, cache.NoticeFailed, cache.NoticeFolder, cache.NoticeLost, "new"} {
		for _, to := range []string{"", "b\x1b[2J"} {
			text := Explain(cache.Notice{Kind: kind, Path: "a\x1b]0;x\x07\x1b[2J", Copy: to, Err: "no\x1b[2J"})
			require.Equal(t, remote.Plain(text), text)
		}
	}
	require.Contains(t, Explain(cache.Notice{Kind: cache.NoticeRecovered, Path: "a"}), "may be incomplete")
}

// A started exec.Cmd can't be started again, also if that failed.
func TestStartFirst(t *testing.T) {
	made := 0
	command := func(dir string) func() *exec.Cmd {
		return func() *exec.Cmd {
			made++
			cmd := exec.Command(os.Args[0], "-test.run=^$") //nolint:gosec // G204: ourselves
			cmd.Dir = dir
			cmd.Env = []string{}
			return cmd
		}
	}
	closed := filepath.Join(t.TempDir(), "closed")
	require.NoError(t, os.Mkdir(closed, 0o600))
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("every folder is open")
	}
	require.NoError(t, startFirst(command(closed), command("")))
	require.Equal(t, 2, made)
	require.ErrorIs(t, startFirst(command(filepath.Join(closed, "..", "none")), command("")), os.ErrNotExist)
	require.Equal(t, 3, made)
}

func TestShareName(t *testing.T) {
	at := func(path string) *Spec {
		s := &Spec{}
		src, err := address.Parse("nas:" + path)
		require.NoError(t, err)
		s.SetSource(src)
		return s
	}
	a, b, long := at("/a/b"), at("/a-b"), at("/"+strings.Repeat("x", 99))
	require.Equal(t, "nas-a-b", shareName(a, []*Spec{a, at("/c")}))
	require.NotEqual(t, shareName(a, []*Spec{a, b}), shareName(b, []*Spec{a, b}))
	require.Equal(t, "nas-a-b", shareName(a, nil)) // the first one keeps it
	require.NotEqual(t, "nas-a-b", shareName(b, []*Spec{a}))
	require.Len(t, shareName(long, nil), 60)
}
