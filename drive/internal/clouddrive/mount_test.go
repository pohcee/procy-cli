//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"os"
	"path/filepath"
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
	r.f.PutObject("procy/there.txt", []byte("from the bucket"), time.Now())
	r.config(storage.Drive{ID: "d1", Mount: where, SaveAfterS: 1}, storage.AccessDevice)
	r.until("mounted", mounted)
	b, err := os.ReadFile(filepath.Join(where, "there.txt"))
	require.NoError(t, err)
	require.Equal(t, "from the bucket", string(b))
	require.NoError(t, os.MkdirAll(filepath.Join(where, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(where, "sub", "here.txt"), []byte("from this computer"), 0o644))
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB > 0 })
	data, _, ok := r.f.Object("procy/sub/here.txt")
	require.True(t, ok)
	require.Equal(t, "from this computer", string(data))
	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 10})
	require.NoError(t, <-r.done)
	r.done <- nil
	_, err = os.ReadFile(filepath.Join(where, "there.txt"))
	require.Error(t, err, "unmounted")
}
