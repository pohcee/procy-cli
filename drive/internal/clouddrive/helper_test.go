//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/pohcee/procy-server/share/storage/gcs"
	"github.com/pohcee/procy-server/share/storage/gcs/gcstest"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// fakeMount stands for FUSE or WinFsp: it keeps the vfs that would be mounted.
type fakeMount struct {
	mu      sync.Mutex
	v       *vfs.VFS
	where   string
	o       drive.MountOptions
	mounts  int
	gone    chan error
	refuse  error
	unmount int
}

func (m *fakeMount) mount(v *vfs.VFS, where string, o drive.MountOptions) (<-chan error, func() error, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse != nil {
		return nil, nil, false, m.refuse
	}
	m.v, m.where, m.o, m.gone = v, where, o, make(chan error, 1)
	m.mounts++
	return m.gone, func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.unmount++
		return nil
	}, false, nil
}

// state returns how many mounts and unmounts there were, and the last place and options.
func (m *fakeMount) state() (mounts, unmounts int, where string, o drive.MountOptions) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounts, m.unmount, m.where, m.o
}

func (m *fakeMount) vfs() *vfs.VFS {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.v
}

type run struct {
	t      *testing.T
	f      *gcstest.Fake
	m      *fakeMount
	in     *io.PipeWriter
	status chan storage.DriveStatus
	done   chan error
	cache  string
}

func start(t *testing.T, change func(*Env)) *run {
	f := gcstest.New(t)
	r := &run{t: t, f: f, m: &fakeMount{}, status: make(chan storage.DriveStatus, 1000), done: make(chan error, 1), cache: t.TempDir()}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r.in = inW
	env := Env{
		Mount: r.m.mount, MayAllowOther: func() bool { return true }, Client: f.Options(), Computer: "pc",
		StatusEvery: 50 * time.Millisecond, RetryEvery: 100 * time.Millisecond, TokenWait: 2 * time.Second, Quick: true,
	}
	if change != nil {
		change(&env)
	}
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m storage.HelperMessage
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.Type == storage.HelperStatus && m.Status != nil {
				r.status <- *m.Status
			}
		}
	}()
	go func() { r.done <- Run(context.Background(), inR, outW, env); _ = outW.Close() }()
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-r.done:
		case <-time.After(20 * time.Second):
			t.Error("the helper didn't end")
		}
	})
	return r
}

func (r *run) send(m storage.HelperMessage) {
	r.t.Helper()
	b, _ := json.Marshal(m)
	_, err := r.in.Write(append(b, '\n'))
	require.NoError(r.t, err)
}

func (r *run) config(d storage.Drive, access string) {
	r.send(storage.HelperMessage{
		Type: storage.HelperConfig, Drive: &d, CacheDir: r.cache,
		Location: &storage.Location{ID: "l1", Kind: "gcs", Bucket: r.f.Bucket, Prefix: "procy/", Access: access},
	})
}

// until waits for a status that ok likes.
func (r *run) until(what string, ok func(storage.DriveStatus) bool) storage.DriveStatus {
	r.t.Helper()
	limit := time.After(15 * time.Second)
	var last storage.DriveStatus
	for {
		select {
		case s := <-r.status:
			if last = s; ok(s) {
				return s
			}
		case <-limit:
			r.t.Fatalf("never %s; last %+v", what, last)
		}
	}
}

func mounted(s storage.DriveStatus) bool { return s.State == storage.DriveMounted }

func write(t *testing.T, v *vfs.VFS, name, data string) {
	t.Helper()
	h, err := v.Root().Create(t.Context(), name, vfs.Mode{Cut: true})
	require.NoError(t, err)
	_, err = h.WriteAt(t.Context(), []byte(data), 0)
	require.NoError(t, err)
	h.Close()
}

func TestConfigTokenStatusStop(t *testing.T) {
	r := start(t, nil)
	r.f.RequireToken("t1", "t2")
	r.config(storage.Drive{ID: "d1", Mount: filepath.Join(t.TempDir(), "x"), Prefix: "drive/", SaveAfterS: 1}, storage.AccessKey)
	s := r.until("mounted", mounted)
	require.Equal(t, "d1", s.ID)
	require.Empty(t, s.Message)
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t1", Expires: time.Now().Add(time.Hour)}})

	write(t, r.m.vfs(), "report.txt", "numbers")
	r.until("the file waits", func(s storage.DriveStatus) bool { return s.UnsavedN == 1 })
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 7 })
	data, o, ok := r.f.Object("procy/drive/report.txt")
	require.True(t, ok)
	require.Equal(t, "numbers", string(data))
	require.NotEmpty(t, o.Metadata[gcs.MTimeKey])

	// An expired token isn't used: the next one is waited for.
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "old", Expires: time.Now().Add(-time.Minute)}})
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t2", Expires: time.Now().Add(time.Hour)}})
	write(t, r.m.vfs(), "second.txt", "more")

	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 10})
	select {
	case err := <-r.done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't stop")
	}
	r.done <- nil // for the cleanup
	_, _, ok = r.f.Object("procy/drive/second.txt")
	require.True(t, ok, "stop waits for the uploads")
	_, unmounts, _, _ := r.m.state()
	require.Equal(t, 1, unmounts)
	var last storage.DriveStatus
	for len(r.status) > 0 {
		last = <-r.status
	}
	require.Equal(t, storage.DriveNotMounted, last.State)
}

func TestRefusedTokenLosesNothing(t *testing.T) {
	r := start(t, nil)
	r.f.RequireToken("t1")
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, storage.AccessKey)
	r.until("mounted", mounted)
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t1", Expires: time.Now().Add(time.Hour)}})
	write(t, r.m.vfs(), "f", "data")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })

	r.f.RequireToken("t2") // t1 was revoked
	write(t, r.m.vfs(), "g", "more")
	time.Sleep(500 * time.Millisecond)
	_, _, ok := r.f.Object("procy/g")
	require.False(t, ok, "not with a refused token")
	r.until("it waits", func(s storage.DriveStatus) bool { return s.UnsavedN == 1 })
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t2", Expires: time.Now().Add(time.Hour)}})
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 8 })
}

func TestDeviceCredentials(t *testing.T) {
	var asked string
	r := start(t, func(e *Env) {
		e.DeviceCredentials = func(path string) (gcs.TokenSource, error) { asked = path; return gcs.StaticToken("dev"), nil }
	})
	r.f.RequireToken("dev")
	r.send(storage.HelperMessage{
		Type: storage.HelperConfig, Drive: &storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, CacheDir: r.cache,
		GoogleCredentials: "/etc/procy/key.json",
		Location:          &storage.Location{ID: "l1", Bucket: r.f.Bucket, Access: storage.AccessDevice},
	})
	r.until("mounted", mounted)
	require.Equal(t, "/etc/procy/key.json", asked)
	write(t, r.m.vfs(), "f", "data")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UploadedB == 4 && s.UnsavedN == 0 })
}

func TestChangesLiveOrMountAgain(t *testing.T) {
	r := start(t, nil)
	d := storage.Drive{ID: "d1", Mount: "/mnt/a", SaveAfterS: 1}
	r.config(d, storage.AccessDevice)
	r.until("mounted", mounted)
	v := r.m.vfs()
	d.FreshS, d.CacheMaxMB = 5, 100
	r.config(d, storage.AccessDevice)
	time.Sleep(200 * time.Millisecond)
	mounts, _, _, _ := r.m.state()
	require.Equal(t, 1, mounts, "settings that can change, change live")
	require.Same(t, v, r.m.vfs())
	require.Equal(t, int64(100)<<20, v.Cache().Limits().MaxSize)

	d.Mount = "/mnt/b"
	r.config(d, storage.AccessDevice)
	r.until("mounted again", func(s storage.DriveStatus) bool { n, _, _, _ := r.m.state(); return mounted(s) && n == 2 })
	_, unmounts, where, _ := r.m.state()
	require.Equal(t, "/mnt/b", where)
	require.Equal(t, 1, unmounts)
}

func TestOnlyForTheClientsAccount(t *testing.T) {
	r := start(t, func(e *Env) { e.MayAllowOther = func() bool { return false } })
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", AllUsers: true}, storage.AccessDevice)
	s := r.until("mounted", mounted)
	require.Equal(t, msgPrivate, s.Message)
	_, _, _, o := r.m.state()
	require.False(t, o.AllUsers)
}

func TestMountFailsThenWorks(t *testing.T) {
	r := start(t, nil)
	r.m.refuse = errors.New("Z: is in use already")
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x"}, storage.AccessDevice)
	s := r.until("not mounted", func(s storage.DriveStatus) bool { return s.State == storage.DriveNotMounted && s.Message != "" })
	require.Contains(t, s.Message, "in use")
	r.m.mu.Lock()
	r.m.refuse = nil
	r.m.mu.Unlock()
	r.until("mounted on a later try", mounted)

	r.m.mu.Lock()
	gone := r.m.gone
	r.m.mu.Unlock()
	gone <- errors.New("fusermount -u")
	r.until("unmounted by somebody", func(s storage.DriveStatus) bool { return s.State == storage.DriveNotMounted })
	r.until("mounted again", mounted)
}

func TestBadConfig(t *testing.T) {
	r := start(t, nil)
	r.send(storage.HelperMessage{Type: storage.HelperConfig, Drive: &storage.Drive{ID: "d1", Mount: "/mnt/x"}, CacheDir: r.cache,
		Location: &storage.Location{Bucket: "No", Access: storage.AccessKey}})
	s := r.until("refused", func(s storage.DriveStatus) bool { return s.Message != "" })
	require.Equal(t, storage.DriveNotMounted, s.State)
	mounts, _, _, _ := r.m.state()
	require.Zero(t, mounts)
}

func TestEndOfInput(t *testing.T) {
	r := start(t, nil)
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 60}, storage.AccessDevice)
	r.until("mounted", mounted)
	write(t, r.m.vfs(), "f", "data")
	require.NoError(t, r.in.Close())
	select {
	case err := <-r.done:
		require.NoError(t, err)
		r.done <- nil
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't end")
	}
	_, _, ok := r.f.Object("procy/f")
	require.True(t, ok, "what waited was uploaded before the end")
}

func TestFeatures(t *testing.T) {
	was := checkSystem
	t.Cleanup(func() { checkSystem = was })
	checkSystem = func() error { return nil }
	require.Equal(t, []string{"drive"}, Features())
	checkSystem = func() error { return errors.New("no FUSE") }
	require.Equal(t, []string{}, Features())
	require.Equal(t, "no FUSE", Why())
}
