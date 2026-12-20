//go:build (linux && (amd64 || arm64)) || windows

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// computer is this one, with a real drive.
type computer struct {
	t   *testing.T
	s   *fakeserver.Server
	api *fakeserver.API
	at  string
	dir string // at, as the functions of the os package need it
}

const source = "nas:/data"

// withDrives skips a test where nothing can be mounted, unless the test run promises that it can.
func withDrives(t *testing.T) *computer {
	if os.Getenv("PROCY_TEST_MOUNT") == "" {
		if err := drive.CheckSystem(); err != nil {
			t.Skip(err)
		}
		if runtime.GOOS == "linux" {
			if _, err := os.Stat("/dev/fuse"); err != nil {
				t.Skip(err)
			}
		}
	}
	s, api := setup(t)
	signIn(t, s)
	c := &computer{t: t, s: s, api: api, at: freePlace(t)}
	c.dir = c.at
	if runtime.GOOS == "windows" {
		c.dir += `\`
	}
	t.Cleanup(func() {
		if out, status := procy("unmount", "--all", "--now"); status != 0 {
			t.Log(out)
		}
		if t.Failed() {
			c.logs()
		}
	})
	return c
}

func (c *computer) logs() {
	base, _ := drive.Base()
	logs, _ := filepath.Glob(filepath.Join(base, "*", "log"))
	for _, path := range logs {
		b, _ := os.ReadFile(path) //nolint:gosec // G304: a test
		c.t.Logf("%s:\n%s", path, b)
	}
}

func (c *computer) path(name string) string { return filepath.Join(c.dir, filepath.FromSlash(name)) }

func (c *computer) write(name, data string) {
	c.t.Helper()
	require.NoError(c.t, os.WriteFile(c.path(name), []byte(data), 0o600))
}

func (c *computer) read(name string) string {
	c.t.Helper()
	b, err := os.ReadFile(c.path(name))
	require.NoError(c.t, err)
	return string(b)
}

func (c *computer) names(dir string) (names []string) {
	c.t.Helper()
	list, err := os.ReadDir(c.path(dir))
	require.NoError(c.t, err)
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

// has waits until the device has a file like this.
func (c *computer) has(name, data string) {
	c.t.Helper()
	var got string
	var there bool
	for begin := time.Now(); time.Since(begin) < 20*time.Second; time.Sleep(10 * time.Millisecond) {
		if got, there = c.s.Storage.Read(name); there && got == data {
			return
		}
	}
	c.t.Fatalf("%s on the device: %t %.100q, not %.100q; there are %q", name, there, got, data, c.s.Storage.Names())
}

type state struct {
	Running bool                    `json:"running"`
	Left    int                     `json:"unsaved_files"`
	Status  *drive.Status           `json:"status"`
	Notices []struct{ Kind string } `json:"notices"`
}

func (c *computer) state() state {
	c.t.Helper()
	var all []state
	require.NoError(c.t, json.Unmarshal([]byte(ok(c.t, "mounts", "--json")), &all))
	require.Len(c.t, all, 1)
	return all[0]
}

func TestRealDrive(t *testing.T) {
	c := withDrives(t)
	c.s.Storage.Write("a.txt", "from the device")
	c.s.Storage.Write("dir/b.txt", "deeper")
	require.Contains(t, ok(t, "mount", source, c.at), "is mapped at "+c.at)
	require.Contains(t, ok(t, "mount", source, c.at), "already")
	require.Contains(t, ok(t, "mounts"), "connected")

	require.Equal(t, []string{"a.txt", "dir"}, c.names(""))
	require.Equal(t, "from the device", c.read("a.txt"))
	require.Equal(t, "deeper", c.read("dir/b.txt"))

	c.write("new.txt", "from here")
	c.has("new.txt", "from here")
	c.write("a.txt", "x")
	c.has("a.txt", "x")
	f, err := os.OpenFile(c.path("a.txt"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("yz")
	require.NoError(t, errors.Join(err, f.Close()))
	require.Equal(t, "xyz", c.read("a.txt"))
	c.has("a.txt", "xyz")
	require.NoError(t, os.Truncate(c.path("a.txt"), 2))
	c.has("a.txt", "xy")

	require.NoError(t, os.MkdirAll(c.path("x/y/z"), 0o700))
	c.write("x/y/z/f", "f")
	c.has("x/y/z/f", "f")
	require.NoError(t, os.Rename(c.path("x/y"), c.path("moved")))
	require.Equal(t, "f", c.read("moved/z/f"))
	c.has("moved/z/f", "f")
	require.NoError(t, os.RemoveAll(c.path("moved")))
	require.NoError(t, os.Remove(c.path("new.txt")))
	require.Equal(t, []string{"a.txt", "dir", "x"}, c.names(""))
	_, err = os.Stat(c.path("new.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)

	big := make([]byte, 20<<20+3)
	for i := range big {
		big[i] = byte(rand.Uint32()) //nolint:gosec // G404,G115: a test
	}
	c.write("big", string(big))
	c.has("big", string(big))
	require.True(t, string(big) == c.read("big"))

	when := time.Date(2020, 1, 2, 3, 4, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(c.path("a.txt"), when, when))
	st, err := os.Stat(c.path("a.txt"))
	require.NoError(t, err)
	require.True(t, st.ModTime().Equal(when), st.ModTime())

	require.Contains(t, ok(t, "unmount", c.at), "is unmapped")
	require.Equal(t, "No drives are mapped.\n", ok(t, "mounts"))
	require.NoDirExists(t, c.dir) // it wasn't there before
}

// saves are the ways in which programs save a file.
func saves(c *computer) map[string]func(name, data string) error {
	write := func(name, data string, flags int) error {
		f, err := os.OpenFile(c.path(name), os.O_WRONLY|flags, 0o600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(data)
		return errors.Join(err, f.Sync(), f.Close())
	}
	ways := map[string]func(name, data string) error{
		"in place": func(name, data string) error { return write(name, data, os.O_TRUNC) },
		"temporary file": func(name, data string) error { // most editors
			return errors.Join(write(name+".tmp", data, os.O_CREATE|os.O_EXCL), os.Rename(c.path(name+".tmp"), c.path(name)))
		},
		"backup by renaming": func(name, data string) error { // vim
			return errors.Join(os.Rename(c.path(name), c.path(name+"~")), write(name, data, os.O_CREATE|os.O_EXCL), os.Remove(c.path(name+"~")))
		},
		"both": func(name, data string) error { // Office
			return errors.Join(write("~$"+name, "me", os.O_CREATE), write("1A2B.tmp", data, os.O_CREATE|os.O_EXCL),
				os.Rename(c.path(name), c.path("3C4D.tmp")), os.Rename(c.path("1A2B.tmp"), c.path(name)),
				os.Remove(c.path("3C4D.tmp")), os.Remove(c.path("~$"+name)))
		},
	}
	addSaves(c, ways)
	return ways
}

func TestRealSaves(t *testing.T) {
	c := withDrives(t)
	ok(t, "mount", source, c.at)
	for way, save := range saves(c) {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, changed there %t", way, changed), func(t *testing.T) {
				before := c.s.Storage.Names()
				name := fmt.Sprintf("plan-%d.txt", len(before))
				c.write(name, "one") // from here: what somebody else makes may take half a minute to be seen
				c.has(name, "one")
				require.Eventually(t, func() bool { return c.state().Left == 0 }, 5*time.Second, 10*time.Millisecond)
				require.Equal(t, "one", c.read(name))
				if changed {
					f, err := os.Open(c.path(name)) // the program has it open meanwhile
					require.NoError(t, err)
					c.s.Storage.Write(name, "theirs")
					require.NoError(t, f.Close())
				}
				require.NoError(t, save(name, "two"))
				require.Equal(t, "two", c.read(name))
				want := []string{"two"}
				if changed {
					want = []string{"theirs", "two"}
				}
				var got []string
				for begin := time.Now(); time.Since(begin) < 15*time.Second; time.Sleep(20 * time.Millisecond) {
					got = nil
					for _, n := range c.s.Storage.Names() {
						if data, _ := c.s.Storage.Read(n); !slices.Contains(before, n) {
							got = append(got, data)
						}
					}
					slices.Sort(got)
					if slices.Equal(got, want) && c.state().Left == 0 {
						break
					}
				}
				require.Equal(t, want, got, "%q", c.s.Storage.Names())
			})
		}
	}
}

// What isn't saved outlives the program of the drive, however it ends.
func TestRealCrash(t *testing.T) {
	c := withDrives(t)
	c.s.Storage.Write("a.txt", "one")
	c.s.Storage.Write("b.txt", "one")
	ok(t, "mount", source, c.at)
	f, err := os.OpenFile(c.path("a.txt"), os.O_WRONLY|os.O_TRUNC, 0)
	require.NoError(t, err)
	c.s.Down(true)
	_, err = f.WriteString("two")
	require.NoError(t, err)
	_ = f.Close()
	require.Eventually(t, func() bool { return c.state().Left == 1 }, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "two", c.read("a.txt"))
	require.Error(t, os.Remove(c.path("b.txt"))) // as it stays on the device
	p, err := os.FindProcess(c.state().Status.PID)
	require.NoError(t, err)
	require.NoError(t, p.Kill())
	require.Eventually(t, func() bool { return !c.state().Running }, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, 1, c.state().Left)
	require.Contains(t, ok(t, "mounts"), "1 file")
	if runtime.GOOS == "linux" { // which keeps it, without anything behind it
		require.Contains(t, ok(t, "unmount", c.at), "ended unexpectedly")
	}

	c.s.Down(false)
	require.Contains(t, ok(t, "mount", source, c.at), "is mapped")
	c.has("a.txt", "two")
}

func TestRealEnds(t *testing.T) {
	c := withDrives(t)
	c.s.Storage.Write("a.txt", "one")
	ok(t, "mount", source, c.at)
	f, err := os.Open(c.path("a.txt"))
	require.NoError(t, err)
	_, err = f.Read(make([]byte, 1))
	require.NoError(t, err)
	if runtime.GOOS != "windows" { // where WinFsp unmounts in any case
		fails(t, "still uses the drive", "unmount", c.at)
		require.Equal(t, "one", c.read("a.txt"))
	}
	require.NoError(t, f.Close())
	other := freePlace(t)
	fails(t, "already", "mount", source, other)
	ok(t, "unmount", source)
	fails(t, "nothing is mapped", "unmount", "--forget", other)
	ok(t, "unmount", "--forget", source)

	ok(t, "mount", "--read-only", source, c.at)
	require.Equal(t, "one", c.read("a.txt"))
	require.Error(t, os.WriteFile(c.path("b.txt"), nil, 0o600))
	require.Error(t, os.WriteFile(c.path("a.txt"), nil, 0o600))
	require.Error(t, os.Remove(c.path("a.txt")))
	require.Contains(t, ok(t, "mounts"), "read-only")
	ok(t, "unmount", "--all")
	require.Equal(t, []string{"a.txt"}, c.s.Storage.Names())

	c.s.SignIn = func(s *fakeserver.Conn, _ fakeserver.Open) error {
		_ = s.JSON(map[string]string{"type": "error", "code": "path_not_found", "message": "There is no folder /data."})
		return errors.New("over")
	}
	fails(t, "There is no folder /data.", "mount", source, c.at)

	// A device that refuses connections made by the server: its message, exit 2, and sshfs but on Windows.
	const why = "nas doesn't accept connections made by the Procy server (its [connections] accept_from_server setting)."
	c.s.SignIn = func(s *fakeserver.Conn, _ fakeserver.Open) error {
		_ = s.JSON(map[string]string{"type": "error", "code": "ERR_CODE_DEVICE_REFUSES_SERVER", "message": why})
		return errors.New("over")
	}
	out, status := procy("mount", source, c.at)
	require.Equal(t, 2, status, out)
	want := "Error: " + why + " Use procy sshfs nas instead.\n"
	if runtime.GOOS == "windows" {
		want = "Error: " + why + "\n"
	}
	require.True(t, strings.HasSuffix(out, want), out)
}

func TestRealManyFiles(t *testing.T) {
	c := withDrives(t)
	ok(t, "mount", source, c.at)
	const n = 2000
	for i := range n {
		c.write(fmt.Sprintf("f%04d", i), fmt.Sprint(i))
	}
	require.Len(t, c.names(""), n)
	ok(t, "unmount", c.at) // waits for all
	require.Len(t, c.s.Storage.Names(), n)
	for i := range n {
		c.has(fmt.Sprintf("f%04d", i), fmt.Sprint(i))
	}
}

func TestRealAtLogin(t *testing.T) {
	c := withDrives(t)
	c.s.Storage.Write("a.txt", "one")
	require.Contains(t, ok(t, "mount", "--at-login", source, c.at), "at each sign-in")
	command := loginCommand(t)
	require.Contains(t, ok(t, "unmount", c.at), "next sign-in")
	require.Contains(t, ok(t, "mounts"), "not mapped")
	startLogin(t, command)
	require.Eventually(t, func() bool { b, err := os.ReadFile(c.path("a.txt")); return err == nil && string(b) == "one" }, 20*time.Second, 50*time.Millisecond)
	ok(t, "unmount", "--forget", c.at)
	require.Empty(t, loginCommand(t))
	require.Equal(t, "No drives are mapped.\n", ok(t, "mounts"))
	t.Setenv("PROCY_TOKEN", "session")
	t.Setenv("PROCY_HOST", c.s.URL)
	fails(t, "--at-login needs", "mount", "--at-login", source, c.at)
}

func TestRealNames(t *testing.T) {
	c := withDrives(t)
	names := []string{"naïve ☕.txt", "Ünïcode", strings.Repeat("n", 200), "a 'b' $c"}
	for _, n := range names {
		c.s.Storage.Write("there/"+n, n)
	}
	odd := []string{"a:b", "what?", "aux.txt", "end."}
	for _, n := range odd {
		c.s.Storage.Write("odd/"+n, n)
	}
	ok(t, "mount", source, c.at)
	for _, n := range names {
		require.Equal(t, n, c.read("there/"+n))
		c.write("here "+n, n)
		c.has("here "+n, n)
	}
	if runtime.GOOS == "windows" {
		got := c.names("odd")
		require.Len(t, got, 4)
		for _, n := range got {
			c.write("odd/"+n, "changed")
		}
		for _, n := range odd {
			c.has("odd/"+n, "changed")
		}
	}
}
