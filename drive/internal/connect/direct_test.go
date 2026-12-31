package connect_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pohcee/procy-server/share/direct"
	"github.com/pohcee/procy-server/share/session"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// directRig is a server that introduces direct connections, and a device that takes them.
func directRig(t *testing.T, org string) *resumeRig {
	t.Helper()
	r := newResumeRig(t)
	t.Setenv(connect.EnvPath, "")
	connect.ForgetLinks(t)
	n, err := direct.NewNet(nil, direct.Port{}, nil)
	require.NoError(t, err)
	t.Cleanup(n.Close)
	p, err := direct.NewPeers(n)
	require.NoError(t, err)
	t.Cleanup(p.Close)
	r.c.Change(func() { r.c.Direct, r.c.Devices["p1"].Links = org, p })
	return r
}

func (r *resumeRig) try(port int) error {
	conn, _, err := connect.Open(r.t.Context(), r.a, connect.Options{Device: "erp-gateway", Port: port, Out: r.out})
	if err == nil {
		r.t.Cleanup(func() { _ = conn.Close() })
	}
	return err
}

const directSaid = "Direct, not through the Procy server."

func TestDirect(t *testing.T) {
	r := directRig(t, session.PathRelay)
	port := fakeserver.EchoServer(t)
	s := r.open(port)
	echo(t, s, "through the server")
	require.Equal(t, session.PathRelay, s.Info.Path)
	require.NotContains(t, r.out.String(), "Procy server", "nothing new is said without a direct connection")

	for _, resumes := range []bool{true, false} {
		r.c.Change(func() { r.c.Devices["p1"].Resume = resumes })
		t.Setenv(connect.EnvPath, "direct")
		before := len(r.c.Seen())
		s = r.open(port)
		require.Equal(t, resumes, s.Resumable())
		require.Equal(t, session.PathDirect, s.Info.Path)
		require.Contains(t, r.out.String(), "Encrypted from this computer to erp-gateway. "+directSaid)
		big := strings.Repeat("0123456789abcdef", 1<<14)
		go func() { _, _ = io.WriteString(s, big); _ = s.CloseWrite() }()
		b, err := io.ReadAll(s)
		require.NoError(t, err)
		require.True(t, big == string(b), "all bytes come back in order")
		require.NoError(t, s.Close())
		require.Less(t, len(r.c.Seen())-before, 40_000, "the server only sees the setup")
	}
	r.c.Change(func() {
		require.NotEmpty(t, r.c.Paths)
		require.Equal(t, session.PathDirect, r.c.Paths[0].Path)
	})
}

// The organization's choice holds for a command that says none, and the person's choice over it.
func TestDirectOrganization(t *testing.T) {
	r := directRig(t, session.PathDirectFirst)
	port := fakeserver.EchoServer(t)
	require.Equal(t, session.PathDirect, r.open(port).Info.Path)
	t.Setenv(connect.EnvPath, "relay")
	require.Equal(t, session.PathRelay, r.open(port).Info.Path)
	t.Setenv(connect.EnvPath, "sideways")
	err := r.try(port)
	require.ErrorContains(t, err, "PROCY_PATH")
}

// A direct stream goes on after a break of the connection through the server that it was set up with.
func TestDirectResume(t *testing.T) {
	r := directRig(t, session.PathDirect)
	s := r.open(fakeserver.EchoServer(t))
	require.True(t, s.Resumable())
	echo(t, s, "before")
	r.c.CutAll()
	before := len(r.c.Seen())
	echo(t, s, strings.Repeat("after ", 20_000))
	require.Equal(t, 1, r.c.ResumeCount())
	require.Less(t, len(r.c.Seen())-before, 40_000, "still direct")
}

type noLinks struct{ session.Links }

func (noLinks) Answer(context.Context, string, string, []string) ([]string, error) {
	return []string{"v=0\r\n"}, nil // nothing that connects
}

// Where none is possible, direct-first goes through the server and says so, and direct is refused before a byte is sent.
func TestDirectImpossible(t *testing.T) {
	r := directRig(t, session.PathDirectFirst)
	port := fakeserver.EchoServer(t)
	refused := func(code string) {
		t.Helper()
		t.Setenv(connect.EnvPath, "direct")
		defer t.Setenv(connect.EnvPath, "")
		before := len(r.c.Seen())
		err := r.try(port)
		var e *connect.Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, connect.ExitNoDirect, e.Exit, e.Message)
		require.Equal(t, code, e.Code)
		require.Equal(t, connect.Final, connect.Classify(e))
		require.Less(t, len(r.c.Seen())-before, 40_000)
	}
	d := r.c.Devices["p1"]

	good := d.Links
	r.c.Change(func() { d.Links = nil })
	s := r.open(port)
	require.Equal(t, session.CodeDirectRefused, s.Info.NoDirect)
	require.Contains(t, r.out.String(), "Through the Procy server: the device takes no direct connection now.")
	echo(t, s, "works")
	refused(session.CodeDirectRefused)

	r.c.Change(func() { d.Links = noLinks{good} })
	s = r.open(port)
	require.Equal(t, session.CodeNoDirect, s.Info.NoDirect)
	require.Contains(t, r.out.String(), "Through the Procy server: the networks don't allow a direct connection.")
	echo(t, s, "works")
	refused(session.CodeNoDirect)

	// another procy doesn't wait for it again
	connect.ForgetLinks(t)
	r.c.Change(func() { d.Links = good })
	require.Equal(t, session.CodeNoDirect, r.open(port).Info.NoDirect)
	dir, err := filepath.Glob(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "*", "direct-failed.json"))
	require.NoError(t, err)
	require.Len(t, dir, 1)
	require.NoError(t, os.Remove(dir[0]))
	require.Equal(t, session.PathDirect, r.open(port).Info.Path)

	// a device that can't be reached encrypted to itself, and an older server
	r.c.Change(func() { d.Encrypted = false })
	refused(session.CodeDirectUnsupported)
	s = r.open(port)
	require.False(t, s.Info.Encrypted)
	r.c.Change(func() { d.Encrypted, r.c.Direct = true, "" })
	refused("server_update_needed")
	require.Equal(t, session.PathRelay, r.open(port).Info.Path)
	r.c.Change(func() { r.c.Old = true })
	refused(connect.CodeOldServer)
}

func TestParsePath(t *testing.T) {
	for in, want := range map[string]string{"relay": "relay", "direct-first": "direct_first", "Direct_First": "direct_first", " direct ": "direct"} {
		p, err := connect.ParsePath(in)
		require.NoError(t, err)
		require.Equal(t, want, p)
	}
	_, err := connect.ParsePath("")
	require.Error(t, err)
}
