//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/stretchr/testify/require"
)

// A real mount: FUSE on Linux, WinFsp on Windows (at a folder that WinFsp makes). PROCY_TEST_MOUNT=1 runs it, as the
// mount tests of procy mount.
func TestRealMount(t *testing.T) {
	if os.Getenv("PROCY_TEST_MOUNT") == "" {
		t.Skip("PROCY_TEST_MOUNT isn't set")
	}
	r := start(t, func(e *Env) { e.Mount, e.MayAllowOther = nil, nil })
	where := filepath.Join(t.TempDir(), "cloud")
	guard(t, where, 2*time.Minute) // after start: its cleanup comes first, before the one that waits for the helper
	r.f.PutObject("procy/there.txt", []byte("from the bucket"), time.Now())
	r.config(storage.Drive{ID: "d1", Mount: where, SaveAfterS: 1}, storage.AccessDevice)
	r.until("mounted", mounted)
	// Not os.ReadFile and os.WriteFile: see ownFile.
	b, err := readOwn(filepath.Join(where, "there.txt"))
	require.NoError(t, err)
	require.Equal(t, "from the bucket", string(b))
	require.NoError(t, os.MkdirAll(filepath.Join(where, "sub"), 0o755))
	require.NoError(t, writeOwn(filepath.Join(where, "sub", "here.txt"), "from this computer"))
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB > 0 })
	data, _, ok := r.f.Object("procy/sub/here.txt")
	require.True(t, ok)
	require.Equal(t, "from this computer", string(data))
	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 10})
	select {
	case err := <-r.done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatalf("the helper didn't stop; its goroutines:\n%s", dump(t))
	}
	r.done <- nil
	require.False(t, isMounted(where), "unmounted")
	_, err = readOwn(filepath.Join(where, "there.txt"))
	require.Error(t, err, "unmounted")
}

// guard keeps a test with a real mount from hanging the test run. This process serves the mount, so a request of its
// own that isn't answered stops it for good: not even the end of the process gets past it (the kernel waits for an
// answer that this process would give). If the test isn't over in time, the goroutines are logged, and the
// connection to the kernel is cut: what waits gets an error then. Another process cuts it too, a little later, in
// case this one can't run any more. At the end of the test, a mount that is still there is taken away, before the
// cleanup that waits for the helper.
func guard(t *testing.T, where string, limit time.Duration) {
	stopCutter := cutLater(t, where, limit+10*time.Second)
	var mu sync.Mutex
	over := false
	timer := time.AfterFunc(limit, func() {
		mu.Lock()
		defer mu.Unlock()
		if over {
			return
		}
		t.Errorf("not over after %s; the mount is cut off. The goroutines:\n%s", limit, dump(t))
		cutOff(t, where)
	})
	t.Cleanup(func() {
		timer.Stop()
		stopCutter()
		mu.Lock()
		over = true
		mu.Unlock()
		if isMounted(where) {
			t.Errorf("%s is still mounted at the end; it is taken away", where)
			cutOff(t, where)
		}
	})
}

// dump returns the stacks of all goroutines. They are also written to a file in $PROCY_TEST_DUMPS, if it is set: the
// output of a test process that can't end isn't shown by go test.
func dump(t *testing.T) string {
	buf := make([]byte, 16<<20)
	buf = buf[:runtime.Stack(buf, true)]
	if dir := os.Getenv("PROCY_TEST_DUMPS"); dir != "" {
		name := filepath.Join(dir, fmt.Sprintf("%s-%d-%d.txt", filepath.Base(t.Name()), os.Getpid(), time.Now().UnixNano()))
		if err := os.MkdirAll(dir, 0o755); err == nil {
			_ = os.WriteFile(name, buf, 0o644) //nolint:gosec // G306: a test's output
		}
	}
	return string(buf)
}
