//go:build linux || windows

package drive

import (
	"context"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage/gcs/gcstest"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// sharedBench is shared storage in a fake bucket, mounted nowhere.
type sharedBench struct {
	t      *testing.T
	s      *fakeserver.Server
	api    *fakeserver.API
	f      *gcstest.Fake
	key    string
	spec   *Spec
	v      chan *vfs.VFS
	gone   chan error
	mu     sync.Mutex
	unmnt  int
	screen *screen
}

func sharedSetup(t *testing.T, rules ...fakeserver.SharedRule) *sharedBench {
	for _, name := range []string{"PROCY_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE", "PROCY_ORG", "DISPLAY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := os.MkdirTemp("", "procy")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("PROCY_DRIVES_DIR", dir)
	b := &sharedBench{t: t, s: fakeserver.New(t), f: gcstest.New(t), v: make(chan *vfs.VFS, 1), gone: make(chan error, 1)}
	b.screen = watchScreen(t)
	b.api = b.s.API()
	b.api.Shared = fakeserver.NewShared(b.f.Bucket, "shared/")
	if len(rules) > 0 {
		b.api.Shared.Rules = rules
	}
	_, err = auth.SaveSession(&auth.Session{Host: b.s.URL, Token: "session", Org: "o1", Expires: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	b.spec = &Spec{Auth: auth.Auth{Host: b.s.URL, From: auth.FromSession, Org: "o1"}, User: "user", Mount: "here"}
	b.spec.SetShared()
	b.spec.Target.Computer = "pc"
	b.key = b.spec.Key()
	require.NoError(t, b.spec.Save())
	o := b.f.Options()
	o.Bucket = ""
	sharedClient = o
	mountFS = func(v *vfs.VFS, _ *Spec, _ bool) (<-chan error, func() error, error) {
		b.v <- v
		return b.gone, func() error { b.mu.Lock(); b.unmnt++; b.mu.Unlock(); return nil }, nil
	}
	t.Cleanup(func() { mountFS, sharedClient = mount, sharedClientDefault })
	return b
}

var sharedClientDefault = sharedClient

func (b *sharedBench) run() (*vfs.VFS, <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	c := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c <- Run(ctx, b.key, RunOptions{Attended: true, Log: io.Discard, Quick: true})
	}()
	b.t.Cleanup(func() { cancel(); wg.Wait() })
	require.NoError(b.t, Attach(b.t.Context(), b.key, &person{}))
	return <-b.v, c
}

func (b *sharedBench) change(f func(sh *fakeserver.Shared)) { b.api.Change(func() { f(b.api.Shared) }) }

func (b *sharedBench) session() (s fakeserver.SharedSession) {
	b.api.Change(func() {
		for _, x := range b.api.Shared.Sessions {
			s = *x
		}
	})
	return s
}

// tokens waits until the drive took two more tokens: one after the change that the test made.
func (b *sharedBench) tokens() {
	b.t.Helper()
	var from int
	b.change(func(sh *fakeserver.Shared) { from = sh.Tokens })
	require.Eventually(b.t, func() bool {
		var now int
		b.change(func(sh *fakeserver.Shared) { now = sh.Tokens })
		return now >= from+2
	}, 5*time.Second, 10*time.Millisecond)
}

func create(t *testing.T, v *vfs.VFS, path, data string) error {
	t.Helper()
	dir, name := v.Root(), path
	if i := lastSlash(path); i >= 0 {
		var err error
		n, err := v.Lookup(t.Context(), path[:i])
		if err != nil {
			return err
		}
		dir, name = n, path[i+1:]
	}
	h, err := dir.Create(t.Context(), name, vfs.Mode{Write: true})
	if err != nil {
		return err
	}
	defer h.Close()
	_, err = h.WriteAt(t.Context(), []byte(data), 0)
	return err
}

func lastSlash(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}

func (b *sharedBench) has(name, data string) {
	b.t.Helper()
	require.Eventually(b.t, func() bool {
		got, _, ok := b.f.Object(name)
		return ok && string(got) == data
	}, 5*time.Second, 10*time.Millisecond, "%s in the bucket: %q", name, b.f.Names())
}

func TestMountSharedReadWrite(t *testing.T) {
	b := sharedSetup(t)
	b.f.PutObject("shared/hello.txt", []byte("from another site"), time.Now())
	b.f.PutObject("outside/secret.txt", []byte("not ours"), time.Now())
	v, over := b.run()

	st, err := Ask(b.key)
	require.NoError(t, err)
	require.Equal(t, remote.Connected, st.State)
	require.False(t, st.ReadOnly)
	require.True(t, st.Encrypted)

	all, err := v.Root().List(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, "hello.txt", all[0].Name)

	require.NoError(t, create(t, v, "new.txt", "from here"))
	b.has("shared/new.txt", "from here")

	s := b.session()
	require.Equal(t, "pc", s.Computer)
	require.Equal(t, "here", s.Mount)
	require.False(t, s.ReadOnly)
	b.tokens() // a heartbeat goes with each new token, with what was transferred
	require.Eventually(t, func() bool { s = b.session(); return s.Reports > 0 && s.Written == int64(len("from here")) }, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, Unmount(t.Context(), b.key, false, func(*Status) {}))
	require.NoError(t, <-over)
	require.True(t, b.session().Closed, "the session is closed when the drive is unmounted")
}

func TestMountSharedReadOnlyRules(t *testing.T) {
	b := sharedSetup(t, fakeserver.SharedRule{Folder: "", Write: false}, fakeserver.SharedRule{Folder: "reports/", Write: true})
	b.f.PutObject("shared/top.txt", []byte("top"), time.Now())
	b.f.PutObject("shared/reports/r.txt", []byte("r"), time.Now())
	v, _ := b.run()

	st, err := Ask(b.key)
	require.NoError(t, err)
	require.False(t, st.ReadOnly, "a folder may be changed")

	require.ErrorIs(t, create(t, v, "x.txt", "no"), syscall.EROFS)
	top, err := v.Lookup(t.Context(), "top.txt")
	require.NoError(t, err)
	require.True(t, top.Attr().ReadOnly)
	_, err = top.Open(t.Context(), vfs.Mode{Write: true})
	require.ErrorIs(t, err, syscall.EROFS)
	_, err = v.Root().Mkdir(t.Context(), "new")
	require.ErrorIs(t, err, syscall.EROFS)
	reports, err := v.Lookup(t.Context(), "reports")
	require.NoError(t, err)
	require.ErrorIs(t, v.Root().Rename(t.Context(), "top.txt", reports, "top.txt", false), syscall.EROFS)
	require.ErrorIs(t, v.Root().Remove(t.Context(), "top.txt"), syscall.EROFS)

	require.NoError(t, create(t, v, "reports/new.txt", "yes"))
	b.has("shared/reports/new.txt", "yes")
	_, _, ok := b.f.Object("shared/x.txt")
	require.False(t, ok)
}

// Only the folders that lead to those of the rules are shown above them.
func TestMountSharedLeadingFolders(t *testing.T) {
	b := sharedSetup(t, fakeserver.SharedRule{Folder: "teams/sales/", Write: true})
	b.f.PutObject("shared/top.txt", []byte("top"), time.Now())
	b.f.PutObject("shared/teams/hr/pay.txt", []byte("no"), time.Now())
	b.f.PutObject("shared/teams/sales/s.txt", []byte("s"), time.Now())
	v, _ := b.run()
	names := func(path string) (all []string) {
		n, err := v.Lookup(t.Context(), path)
		require.NoError(t, err)
		list, err := n.List(t.Context())
		require.NoError(t, err)
		for _, x := range list {
			all = append(all, x.Name)
		}
		return all
	}
	require.Equal(t, []string{"teams"}, names(""))
	require.Equal(t, []string{"sales"}, names("teams"))
	require.Equal(t, []string{"s.txt"}, names("teams/sales"))
	sales, err := v.Lookup(t.Context(), "teams/sales")
	require.NoError(t, err)
	_, err = v.Root().Mkdir(t.Context(), "teams")
	require.ErrorIs(t, err, syscall.EROFS)
	_, err = sales.Mkdir(t.Context(), "sub")
	require.NoError(t, err)
	require.ErrorIs(t, create(t, v, "teams/x.txt", "no"), syscall.EROFS)
	require.NoError(t, create(t, v, "teams/sales/y.txt", "yes"))
	b.has("shared/teams/sales/y.txt", "yes")
}

// A rule that is removed while the drive is mounted: with the next token, changes are refused, and what was written
// meanwhile stays on this computer.
func TestTokenAfterRuleRemoved(t *testing.T) {
	b := sharedSetup(t)
	v, _ := b.run()
	h, err := v.Root().Create(t.Context(), "open.txt", vfs.Mode{Write: true})
	require.NoError(t, err)
	b.change(func(sh *fakeserver.Shared) { sh.Rules = []fakeserver.SharedRule{{Folder: "", Write: false}} })
	b.tokens()
	_, err = h.WriteAt(t.Context(), []byte("written"), 0)
	require.NoError(t, err)
	h.Close()
	require.ErrorIs(t, create(t, v, "later.txt", "no"), syscall.EROFS)
	b.screen.has(t, "open.txt", "Read only")
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.Equal(t, 1, st.UnsavedFiles, "kept, not dropped")
	_, _, ok := b.f.Object("shared/open.txt")
	require.False(t, ok)
}

func TestSharedDriveAccessEnded(t *testing.T) {
	b := sharedSetup(t)
	v, over := b.run()
	b.change(func(sh *fakeserver.Shared) { sh.Full = true })
	b.tokens()
	h, err := v.Root().Create(t.Context(), "unsaved.txt", vfs.Mode{Write: true})
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.Nil(t, h)
	// a file that was open before stays unsaved
	b.change(func(sh *fakeserver.Shared) { sh.Full = false })
	b.tokens()
	h, err = v.Root().Create(t.Context(), "unsaved.txt", vfs.Mode{Write: true})
	require.NoError(t, err)
	b.change(func(sh *fakeserver.Shared) { sh.Full = true })
	b.tokens()
	_, err = h.WriteAt(t.Context(), []byte("keep me"), 0)
	require.NoError(t, err)
	h.Close()
	b.screen.has(t, "unsaved.txt", "Shared storage is full")

	b.change(func(sh *fakeserver.Shared) {
		for _, s := range sh.Sessions {
			s.Ended = true
		}
	})
	select {
	case err := <-over:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the drive doesn't end")
	}
	b.mu.Lock()
	require.Equal(t, 1, b.unmnt)
	b.mu.Unlock()
	b.screen.has(t, "An administrator ended this session of shared storage", "(1 file) is kept on this computer")
	require.Equal(t, 1, Left(b.key), "what wasn't saved stays")
	all, err := All()
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.NotEmpty(t, all[0].Notices)
	require.Equal(t, noticeEnded, all[0].Notices[len(all[0].Notices)-1].Kind)
	require.False(t, b.session().Closed, "the server ended it")
}

// Full during a write: the save fails with a clear message, the file stays on this computer, and it is saved when
// there is room again.
func TestFullKeepsUnsaved(t *testing.T) {
	b := sharedSetup(t)
	v, _ := b.run()
	h, err := v.Root().Create(t.Context(), "big.bin", vfs.Mode{Write: true})
	require.NoError(t, err)
	b.change(func(sh *fakeserver.Shared) { sh.Full = true })
	b.tokens()
	_, err = h.WriteAt(t.Context(), make([]byte, 1<<20), 0)
	require.NoError(t, err)
	h.Close()
	b.screen.has(t, "big.bin", "Shared storage is full")
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.Equal(t, 1, st.UnsavedFiles)
	require.ErrorIs(t, create(t, v, "more.txt", "x"), syscall.ENOSPC)

	b.change(func(sh *fakeserver.Shared) { sh.Full = false })
	require.Eventually(t, func() bool { _, o, ok := b.f.Object("shared/big.bin"); return ok && o.Size == 1<<20 }, 10*time.Second, 20*time.Millisecond)
}

func TestMountSharedNoAccess(t *testing.T) {
	b := sharedSetup(t)
	b.change(func(sh *fakeserver.Shared) { sh.Refuse, sh.RefuseCode = 403, "no_access" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	over := make(chan error, 1)
	go func() { over <- Run(ctx, b.key, RunOptions{Attended: true, Log: io.Discard, Quick: true}) }()
	err := Attach(t.Context(), b.key, &person{})
	require.ErrorContains(t, err, "You have no access to shared storage")
	require.Error(t, <-over)
}

func TestMountSharedOldServer(t *testing.T) {
	b := sharedSetup(t)
	b.api.Change(func() { b.api.Shared = nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = Run(ctx, b.key, RunOptions{Attended: true, Log: io.Discard, Quick: true}) }()
	err := Attach(t.Context(), b.key, &person{})
	require.ErrorContains(t, err, "has no shared storage")
}

// The drive asked for read only gets read-only tokens, and is read only.
func TestTokenReadOnlyAsked(t *testing.T) {
	b := sharedSetup(t)
	b.spec.Target.ReadOnly = true
	require.NoError(t, b.spec.Save())
	b.key = b.spec.Key()
	v, _ := b.run()
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.True(t, st.ReadOnly)
	require.True(t, b.session().ReadOnly)
	require.ErrorIs(t, create(t, v, "x.txt", "no"), syscall.EROFS)
}

// A rule's folder that the bucket has nothing in yet is there, empty, and can be used.
func TestMountSharedEmptyRuleFolder(t *testing.T) {
	b := sharedSetup(t, fakeserver.SharedRule{Folder: "teams/sales/", Write: true})
	v, _ := b.run()
	n, err := v.Lookup(t.Context(), "teams/sales")
	require.NoError(t, err)
	require.True(t, n.IsDir())
	list, err := n.List(t.Context())
	require.NoError(t, err)
	require.Empty(t, list)
	require.NoError(t, create(t, v, "teams/sales/first.txt", "1"))
	b.has("shared/teams/sales/first.txt", "1")
}

// What a short session transferred is reported when it ends, before it is closed.
func TestSharedSessionLastReport(t *testing.T) {
	b := sharedSetup(t)
	v, over := b.run()
	require.NoError(t, create(t, v, "a.txt", "12345"))
	b.has("shared/a.txt", "12345")
	require.NoError(t, Unmount(t.Context(), b.key, false, func(*Status) {}))
	require.NoError(t, <-over)
	s := b.session()
	require.True(t, s.Closed)
	require.Equal(t, int64(5), s.Written)
}

// An unmount that waits for the saves doesn't wait for a file that the person may not save any more (a rule was removed
// after it was written): the drive is unmounted, and the file stays on this computer.
func TestUnmountDoesntWaitForRefusedSaves(t *testing.T) {
	b := sharedSetup(t)
	v, over := b.run()
	h, err := v.Root().Create(t.Context(), "open.txt", vfs.Mode{Write: true})
	require.NoError(t, err)
	b.change(func(sh *fakeserver.Shared) { sh.Rules = []fakeserver.SharedRule{{Folder: "", Write: false}} })
	b.tokens()
	_, err = h.WriteAt(t.Context(), []byte("written"), 0)
	require.NoError(t, err)
	h.Close()
	b.screen.has(t, "open.txt", "Read only")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, Unmount(ctx, b.key, false, func(*Status) {}))
	require.NoError(t, <-over)
	require.True(t, b.session().Closed)
	require.Equal(t, 1, Left(b.key), "what wasn't saved stays")
}

// A drive's program that is stuck doesn't hold up procy unmount for ever.
func TestUnmountOfAStuckDrive(t *testing.T) {
	dir, err := os.MkdirTemp("", "procy")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("PROCY_DRIVES_DIR", dir)
	key := "0123456789ab"
	at, err := Dir(key)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(at, 0o700))
	l, err := listen(at)
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	heard := make(chan struct{})
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Read(make([]byte, 100)) // the request, and then nothing
		close(heard)
		<-t.Context().Done()
	}()
	was := unmountSilence
	unmountSilence = 300 * time.Millisecond
	t.Cleanup(func() { unmountSilence = was })
	require.ErrorIs(t, Unmount(t.Context(), key, false, func(*Status) {}), ErrNoAnswer)
	<-heard
}

// While Procy storage is full, a server that knows the capability storage_full keeps write access: files and folders
// can be deleted, and renamed, to make room; new data is refused with "disk full". When there is room again, writes work
// without a new mount.
func TestStorageFullDeletes(t *testing.T) {
	b := sharedSetup(t)
	b.f.PutObject("shared/old.bin", []byte("old data"), time.Now())
	b.f.PutObject("shared/keep.txt", []byte("keep"), time.Now())
	b.f.PutObject("shared/dir/inner.txt", []byte("inner"), time.Now())
	v, _ := b.run()
	require.Equal(t, []string{"storage_full"}, b.session().Capabilities)
	b.change(func(sh *fakeserver.Shared) { sh.Full = true })
	b.tokens()

	st, err := Ask(b.key)
	require.NoError(t, err)
	require.False(t, st.ReadOnly)
	require.Contains(t, st.Note, "Shared storage is full")

	require.ErrorIs(t, create(t, v, "new.txt", "x"), syscall.ENOSPC)
	_, err = v.Root().Mkdir(t.Context(), "newdir")
	require.ErrorIs(t, err, syscall.ENOSPC)
	keep, err := v.Lookup(t.Context(), "keep.txt")
	require.NoError(t, err)
	require.False(t, keep.Attr().ReadOnly)
	_, err = keep.Open(t.Context(), vfs.Mode{Write: true})
	require.ErrorIs(t, err, syscall.ENOSPC)

	require.NoError(t, v.Root().Remove(t.Context(), "old.bin"))
	require.Eventually(t, func() bool { _, _, ok := b.f.Object("shared/old.bin"); return !ok }, 5*time.Second, 10*time.Millisecond)
	dir, err := v.Lookup(t.Context(), "dir")
	require.NoError(t, err)
	require.NoError(t, dir.Remove(t.Context(), "inner.txt"))
	require.NoError(t, v.Root().Remove(t.Context(), "dir"))
	require.NoError(t, v.Root().Rename(t.Context(), "keep.txt", v.Root(), "kept.txt", false))
	b.has("shared/kept.txt", "keep")

	b.change(func(sh *fakeserver.Shared) { sh.Full = false })
	b.tokens()
	require.NoError(t, create(t, v, "new.txt", "room again"))
	b.has("shared/new.txt", "room again")
	st, err = Ask(b.key)
	require.NoError(t, err)
	require.Empty(t, st.Note)
}

// An older server, without storage_full, gives read-only tokens while Procy storage is full: nothing changes, as
// before.
func TestStorageFullOldServer(t *testing.T) {
	b := sharedSetup(t)
	b.f.PutObject("shared/old.bin", []byte("old data"), time.Now())
	b.api.Shared.Old = true
	v, _ := b.run()
	b.change(func(sh *fakeserver.Shared) { sh.Full = true })
	b.tokens()
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.False(t, st.ReadOnly)
	require.Contains(t, st.Note, "Shared storage is full")
	require.ErrorIs(t, create(t, v, "new.txt", "x"), syscall.ENOSPC)
	require.ErrorIs(t, v.Root().Remove(t.Context(), "old.bin"), syscall.ENOSPC)
	_, _, ok := b.f.Object("shared/old.bin")
	require.True(t, ok)

	b.change(func(sh *fakeserver.Shared) { sh.Full = false })
	b.tokens()
	require.NoError(t, v.Root().Remove(t.Context(), "old.bin"))
	require.NoError(t, create(t, v, "new.txt", "room again"))
	b.has("shared/new.txt", "room again")
}

// A session opened before the server knew storage_full (it was upgraded meanwhile) gets read-only tokens while full,
// with storage_full: the drive says full, as with an older server, not read only.
func TestStorageFullSessionOfOlderServer(t *testing.T) {
	b := sharedSetup(t)
	v, _ := b.run()
	b.change(func(sh *fakeserver.Shared) {
		for _, s := range sh.Sessions {
			s.Capabilities = nil
		}
		sh.Full = true
	})
	b.tokens()
	st, err := Ask(b.key)
	require.NoError(t, err)
	require.False(t, st.ReadOnly)
	require.Contains(t, st.Note, "Shared storage is full")
	require.ErrorIs(t, create(t, v, "new.txt", "x"), syscall.ENOSPC)
}
