package connect_test

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

func TestParseTarget(t *testing.T) {
	for in, want := range map[string]struct {
		host string
		port int
	}{
		"22": {"", 22}, "10.0.0.5:3389": {"10.0.0.5", 3389}, "[fe80::1]:22": {"fe80::1", 22}, "nas.local:445": {"nas.local", 445},
	} {
		host, port, err := connect.ParseTarget(in)
		require.NoError(t, err, in)
		require.Equal(t, want.host, host, in)
		require.Equal(t, want.port, port, in)
	}
	for _, bad := range []string{"", "0", "65536", "x", ":22", "fe80::1:22", "a:b"} {
		_, _, err := connect.ParseTarget(bad)
		require.Error(t, err, bad)
	}
	require.Equal(t, "[::1]:22", connect.Options{Host: "::1", Port: 22}.Target())
	require.Equal(t, "127.0.0.1:80", connect.Options{Port: 80}.Target())
}

// Only these sentences are said about a connection.
func TestSentences(t *testing.T) {
	i := connect.Info{ClientName: "pacs-gateway", User: "jason", Encrypted: true}
	require.Equal(t, "Connected to pacs-gateway as jason. Encrypted from this computer to pacs-gateway.", connect.Connected(i))
	i.Plain = true
	require.Equal(t, "Encrypted from this computer to pacs-gateway.", connect.Sentence(i))
	i.Encrypted = false
	require.Equal(t, "Not encrypted between this computer and Procy.", connect.Sentence(i))
	i.Plain = false
	require.Equal(t, "Encrypted to Procy, and from Procy to pacs-gateway.", connect.Sentence(i))
}

// The Windows commands use Open in their own process.
func TestOpenInProcess(t *testing.T) {
	for _, name := range []string{"PROCY_CREDENTIALS", "RPORT_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE", "PROCY_ORG", "PROCY_END_TO_END"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if !fakeserver.SessionBuilt() {
		t.Cleanup(connect.SetSession(fakeserver.FakeKey, fakeserver.FakeDial))
	}
	s := fakeserver.New(t)
	c := s.Connect(s.API())
	port := fakeserver.EchoServer(t)
	a := &auth.Auth{Host: s.URL, From: auth.FromToken, Secret: "session"}
	var out bytes.Buffer
	conn, info, err := connect.Open(t.Context(), a, connect.Options{Device: "pacs-gateway", Port: port, Scheme: "rdp", Out: &out})
	require.NoError(t, err)
	require.True(t, info.Encrypted)
	require.Equal(t, "p1", info.ClientID)
	require.Equal(t, "Connected to pacs-gateway as user. Encrypted from this computer to pacs-gateway.\n", out.String())
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.(*connect.Stream).CloseWrite())
	b, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "ping", string(b))
	require.NoError(t, conn.Close())
	require.ErrorIs(t, conn.SetDeadline(time.Now()), errors.ErrUnsupported)
	require.Equal(t, "rdp", c.LastQuery().Get("scheme"))

	c.Change(func() { c.RefuseSocket = "not_allowed" })
	_, _, err = connect.Open(t.Context(), a, connect.Options{Device: "pacs-gateway", Port: port})
	var e *connect.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, connect.ExitRefused, e.Exit)
	require.Equal(t, "not_allowed", e.Code)
}

// A name or user of the server can't rewrite the line.
func TestSentencesPlain(t *testing.T) {
	i := connect.Info{ClientName: "a\r\x1b[2Kb", User: "u\x1b]0;x\x07", Encrypted: true}
	require.Equal(t, "Connected to a[2Kb as u]0;x. Encrypted from this computer to a[2Kb.", connect.Connected(i))
	i.Encrypted = false
	require.Equal(t, "Encrypted to Procy, and from Procy to a[2Kb.", connect.Sentence(i))
}

// A plain stream (mode server) can't be half-closed: the server ignores the eof. CloseWrite ends it both ways, and
// what is read then ends as at an end.
func TestPlainCloseWrite(t *testing.T) {
	for _, name := range []string{"PROCY_CREDENTIALS", "RPORT_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE", "PROCY_ORG", "PROCY_END_TO_END"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if !fakeserver.SessionBuilt() {
		t.Cleanup(connect.SetSession(fakeserver.FakeKey, fakeserver.FakeDial))
	}
	s := fakeserver.New(t)
	c := s.Connect(s.API())
	c.AddDevice("p2", "old-box", "o1", false)
	port := fakeserver.EchoServer(t)
	a := &auth.Auth{Host: s.URL, From: auth.FromToken, Secret: "session"}
	conn, info, err := connect.Open(t.Context(), a, connect.Options{Device: "old-box", Port: port})
	require.NoError(t, err)
	require.False(t, info.Encrypted)
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, 1, c.OpenSockets())
	require.NoError(t, conn.(*connect.Stream).CloseWrite())
	require.Eventually(t, func() bool { return c.OpenSockets() == 0 }, 5*time.Second, 10*time.Millisecond)
	_, err = conn.Read(got)
	require.ErrorIs(t, err, io.EOF)
	require.Nil(t, conn.(*connect.Stream).Ended())
	require.NoError(t, conn.Close())
}
