//go:build (linux && (amd64 || arm64)) || windows

package cli

import (
	"os"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage/gcs/gcstest"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

func TestMountSharedParse(t *testing.T) {
	a := &app{}
	o, err := a.parseMount(&params{args: []string{"shared", "S:", "--read-only", "--cache-size", "20GB"}})
	require.NoError(t, err)
	require.True(t, isShared(o.source))
	require.Equal(t, "S:", o.where)
	require.True(t, o.readOnly)
	require.Equal(t, int64(20e9), o.cacheSize)
	_, err = a.parseMount(&params{args: []string{"shared", "S:", "--cache-size", "lots"}})
	require.ErrorContains(t, err, "isn't a size")
	o, err = a.parseMount(&params{args: nil})
	require.NoError(t, err)
	require.Empty(t, o.source)

	s, api := setup(t)
	signIn(t, s)
	fails(t, "--cache-size is for shared storage only", "mount", "nas:/x", "here", "--cache-size", "1GB")
	fails(t, "--as is for a device's folders", "mount", "shared", "here", "--as", "bob")
	fails(t, "has no shared storage", "mount", "shared", t.TempDir())
	api.Change(func() { api.Shared = fakeserver.NewShared("example-shared", ""); api.Shared.Enabled = false })
	fails(t, "isn't turned on in this organization", "mount", "shared", t.TempDir())
	api.Change(func() { api.Shared.Enabled, api.Shared.Access = true, "none" })
	fails(t, "you have no access to shared storage", "mount", "shared", t.TempDir())
	require.Contains(t, ok(t, "help", "mount"), "mount shared S:")
	require.Contains(t, ok(t, "help"), "mount shared FOLDER")
}

// procy mount without arguments lists the drives, and says that shared storage can be mounted.
func TestMountListShowsShared(t *testing.T) {
	s, api := setup(t)
	require.Equal(t, "No drives are mapped.\n", ok(t, "mount"), "not signed in: only this computer's drives")
	signIn(t, s)
	require.Equal(t, "No drives are mapped.\n", ok(t, "mount"), "a server without shared storage")
	api.Change(func() { api.Shared = fakeserver.NewShared("example-shared", ""); api.Shared.Name = "Team files" })
	out := ok(t, "mount")
	require.Contains(t, out, `Shared storage "Team files" of your organization can be mounted here (beta): procy mount shared`)
	api.Change(func() { api.Shared.Access = "none" })
	require.Equal(t, "No drives are mapped.\n", ok(t, "mount"))
}

func TestRealSharedDrive(t *testing.T) {
	c := withDrives(t)
	f := gcstest.New(t)
	t.Setenv("STORAGE_EMULATOR_HOST", f.URL)
	c.api.Change(func() { c.api.Shared = fakeserver.NewShared(f.Bucket, "org/") })
	f.PutObject("org/hello.txt", []byte("from another site"), time.Now())
	out := ok(t, "mount", "shared", c.at)
	require.Contains(t, out, "Shared storage is mapped at "+c.at)
	require.Contains(t, out, "beta")
	require.Contains(t, ok(t, "mount", "shared", c.at), "already")
	require.Contains(t, ok(t, "mounts"), "shared")
	require.Equal(t, "from another site", c.read("hello.txt"))
	c.write("new.txt", "from here")
	require.Eventually(t, func() bool { b, _, ok := f.Object("org/new.txt"); return ok && string(b) == "from here" }, 20*time.Second, 20*time.Millisecond)

	// full: new data is refused, deleting makes room
	c.api.Change(func() { c.api.Shared.Full = true })
	require.Eventually(t, func() bool {
		return os.WriteFile(c.path("full.txt"), []byte("no"), 0o600) != nil
	}, 20*time.Second, 50*time.Millisecond, "new files are refused while full")
	full := c.at + ": Shared storage is full" // the note while it is; a file written just before is told of too
	require.Contains(t, ok(t, "mounts"), full)
	require.NoError(t, os.Remove(c.path("new.txt")))
	require.Eventually(t, func() bool { _, _, ok := f.Object("org/new.txt"); return !ok }, 20*time.Second, 20*time.Millisecond)
	c.api.Change(func() { c.api.Shared.Full = false })
	require.Eventually(t, func() bool {
		return os.WriteFile(c.path("room.txt"), []byte("room again"), 0o600) == nil
	}, 20*time.Second, 50*time.Millisecond, "writes work again")
	require.Eventually(t, func() bool { b, _, ok := f.Object("org/room.txt"); return ok && string(b) == "room again" }, 20*time.Second, 20*time.Millisecond)
	require.NotContains(t, ok(t, "mounts"), full)

	c.api.Change(func() { c.api.Shared.Rules = []fakeserver.SharedRule{{Folder: "", Write: false}} })
	require.Eventually(t, func() bool {
		err := os.WriteFile(c.path("later.txt"), []byte("no"), 0o600)
		return err != nil // read-only file system; on Windows, write protected
	}, 20*time.Second, 50*time.Millisecond, "writes are refused within a token")

	require.Contains(t, ok(t, "unmount", "shared"), "is unmapped")
	var closed bool
	c.api.Change(func() {
		for _, x := range c.api.Shared.Sessions {
			closed = x.Closed
		}
	})
	require.True(t, closed)
}
