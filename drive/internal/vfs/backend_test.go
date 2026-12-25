package vfs

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/fakebucket"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// The tests run against the fake Procy server (a device's folder over SFTP or SMB), and again against a fake Google
// Cloud Storage bucket (a cloud drive): TestOnGCS runs them in another process with PROCY_TEST_BACKEND=gcs. Those that
// need what only the fake server can do (hooks at points of a request, folding case, …) take fakeServer and are
// skipped there.
var onGCS = os.Getenv("PROCY_TEST_BACKEND") == "gcs"

// server is where the drive's files are, with what somebody else does there.
type server struct {
	*fakeserver.Server // nil on GCS
	Storage            storage
	bucket             *fakebucket.Bucket
}

// storage is what tests do there besides the drive: as a colleague on the device, or another program at the bucket.
type storage interface {
	Write(name, data string)
	WriteAt(name, data string, mtime int64)
	Read(name string) (string, bool)
	Names() []string // of files
	Delete(name string)
}

type fakeStorage struct{ *fakeserver.Storage }

func (s fakeStorage) Write(name, data string)                { s.Storage.Write(name, data) }
func (s fakeStorage) WriteAt(name, data string, mtime int64) { s.Storage.WriteAt(name, data, mtime) }

// newServer is the fake server, or on GCS a bucket.
func newServer(t *testing.T) *server {
	if onGCS {
		b := fakebucket.New(t)
		return &server{Storage: b, bucket: b}
	}
	return fakeServer(t)
}

// fakeServer is the fake server, for tests that need what only it can do. They are skipped on GCS.
func fakeServer(t *testing.T) *server {
	if onGCS {
		t.Skip("this test needs the fake Procy server")
	}
	s := fakeserver.New(t)
	return &server{Server: s, Storage: fakeStorage{s.Storage}}
}

// cutSome breaks the connection when cut says so.
func (s *server) cutSome(cut func() bool) {
	if s.bucket != nil {
		s.bucket.CutSome(cut)
		return
	}
	s.Hook(func(fakeserver.Point, *fakeserver.Request, int64) error {
		if cut() {
			return fakeserver.ErrCut
		}
		return nil
	})
}

// Down refuses all connections, and cuts those there are.
func (s *server) Down(down bool) {
	if s.bucket != nil {
		s.bucket.Down(down)
		return
	}
	s.Server.Down(down)
}

// remote is a cloud drive of the bucket.
func remoteOf(t *testing.T, b *fakebucket.Bucket) Remote { return trace(t, b.Remote(t)) }

// TestOnGCS runs the tests of this package again with a bucket in the place of the device.
func TestOnGCS(t *testing.T) {
	if onGCS {
		t.Skip("this is the run on GCS")
	}
	if testing.Short() {
		t.Skip("short")
	}
	args := []string{"-test.run=.", "-test.count=1"}
	if testing.Verbose() {
		args = append(args, "-test.v")
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...) //nolint:gosec // G204: this test program
	cmd.Env = append(os.Environ(), "PROCY_TEST_BACKEND=gcs")
	out, err := cmd.CombinedOutput()
	if err != nil || testing.Verbose() {
		t.Log(string(out))
	}
	if err != nil {
		t.Fatal(err)
	}
}

// traced logs what a remote is asked and answers, when a test fails (PROCY_TEST_TRACE=1).
type traced struct {
	Remote
	t  *testing.T
	mu sync.Mutex
	l  []string
}

func trace(t *testing.T, r Remote) Remote {
	if os.Getenv("PROCY_TEST_TRACE") == "" {
		return r
	}
	x := &traced{Remote: r, t: t}
	t.Cleanup(func() {
		if t.Failed() {
			x.mu.Lock()
			t.Log("\n" + strings.Join(x.l, "\n"))
			x.mu.Unlock()
		}
	})
	return x
}

func (x *traced) log(format string, args ...any) {
	x.mu.Lock()
	x.l = append(x.l, time.Now().Format("05.000000 ")+fmt.Sprintf(format, args...))
	x.mu.Unlock()
}

func exp(e *remote.Expect) string {
	if e == nil {
		return "-"
	}
	if e.Absent {
		return "absent"
	}
	return fmt.Sprintf("%d@%d", e.Size, e.MTime/1e9%1000)
}

func ent(e *remote.Entry) string {
	if e == nil {
		return "nil"
	}
	return fmt.Sprintf("%d@%d", e.Size, e.MTime/1e9%1000)
}

func (x *traced) Stat(ctx context.Context, path string) (*remote.Entry, error) {
	e, err := x.Remote.Stat(ctx, path)
	x.log("stat %s → %s %v", path, ent(e), err)
	return e, err
}

func (x *traced) List(ctx context.Context, path string) ([]remote.Entry, error) {
	all, err := x.Remote.List(ctx, path)
	var s []string
	for _, e := range all {
		s = append(s, e.Name+"="+ent(&e))
	}
	x.log("list %s → %v %v", path, s, err)
	return all, err
}

func (x *traced) Read(ctx context.Context, path string, off, n int64, e *remote.Expect, each func([]byte) error) (*remote.Entry, error) {
	var got []byte
	r, err := x.Remote.Read(ctx, path, off, n, e, func(b []byte) error { got = append(got, b...); return each(b) })
	x.log("read %s %d+%d %s → %s %q %v", path, off, n, exp(e), ent(r), got, err)
	return r, err
}

func (x *traced) Put(ctx context.Context, path string, size, mtime int64, e *remote.Expect, from io.ReaderAt) (*remote.Entry, error) {
	b := make([]byte, size)
	_, _ = from.ReadAt(b, 0)
	r, err := x.Remote.Put(ctx, path, size, mtime, e, from)
	x.log("put %s %q %s → %s %v", path, b, exp(e), ent(r), err)
	return r, err
}

func (x *traced) SetTime(ctx context.Context, path string, mtime int64, e *remote.Expect) (*remote.Entry, error) {
	r, err := x.Remote.SetTime(ctx, path, mtime, e)
	x.log("settime %s %d %s → %s %v", path, mtime/1e9%1000, exp(e), ent(r), err)
	return r, err
}

func (x *traced) Mkdir(ctx context.Context, path string) error {
	err := x.Remote.Mkdir(ctx, path)
	x.log("mkdir %s → %v", path, err)
	return err
}

func (x *traced) Remove(ctx context.Context, path string, dir bool) error {
	err := x.Remote.Remove(ctx, path, dir)
	x.log("remove %s %v → %v", path, dir, err)
	return err
}

func (x *traced) RemoveIf(ctx context.Context, path string, e *remote.Expect) error {
	err := x.Remote.RemoveIf(ctx, path, e)
	x.log("removeif %s %s → %v", path, exp(e), err)
	return err
}

func (x *traced) Rename(ctx context.Context, from, to string, replace bool, e *remote.Expect) (*remote.Entry, error) {
	r, err := x.Remote.Rename(ctx, from, to, replace, e)
	x.log("rename %s %s %v %s → %s %v", from, to, replace, exp(e), ent(r), err)
	return r, err
}
