package cache

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/pohcee/procy-cli/drive/internal/fakebucket"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/gcsremote"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// The tests run against the fake Procy server, and again against a fake Google Cloud Storage bucket (a cloud drive):
// TestOnGCS runs them in another process with PROCY_TEST_BACKEND=gcs. Those that need what only the fake server can
// do call fakeOnly and are skipped there.
var onGCS = os.Getenv("PROCY_TEST_BACKEND") == "gcs"

func fakeOnly(t *testing.T) {
	if onGCS {
		t.Skip("this test needs the fake Procy server")
	}
}

// server is where the files are, with what somebody else does there.
type server struct {
	*fakeserver.Server // nil on GCS
	Storage            storage
	bucket             *fakebucket.Bucket
}

type storage interface {
	Write(name, data string)
	WriteAt(name, data string, mtime int64)
	Read(name string) (string, bool)
	Names() []string
	Delete(name string)
}

type fakeStorage struct{ *fakeserver.Storage }

func (s fakeStorage) Write(name, data string)                { s.Storage.Write(name, data) }
func (s fakeStorage) WriteAt(name, data string, mtime int64) { s.Storage.WriteAt(name, data, mtime) }

func newServer(t *testing.T) *server {
	if onGCS {
		b := fakebucket.New(t)
		return &server{Storage: b, bucket: b}
	}
	s := fakeserver.New(t)
	return &server{Server: s, Storage: fakeStorage{s.Storage}}
}

// Down refuses all connections, and cuts those there are.
func (s *server) Down(down bool) {
	if s.bucket != nil {
		s.bucket.Down(down)
		return
	}
	s.Server.Down(down)
}

// testRemote is what tests use of a remote.
type testRemote interface {
	Remote
	Rename(ctx context.Context, from, to string, replace bool, expect *remote.Expect) (*remote.Entry, error)
}

// readBytes is how much was read from the server.
func (w *world) readBytes() int64 {
	switch r := w.r.(type) {
	case *remote.Client:
		return r.Stats().Read.Load()
	case *gcsremote.Remote:
		_, down := r.Transferred()
		return down
	}
	return 0
}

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
