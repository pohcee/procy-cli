package tunnel

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

func TestRank(t *testing.T) {
	for acl, want := range map[string]int{
		"203.0.113.7": 0, " 203.0.113.7 ": 0, "": 2, "0.0.0.0/0": 2, "10.0.0.1,0.0.0.0": 2, "10.0.0.1, 203.0.113.7": 1,
		"203.0.113.0/24": 1, "203.0.112.0/23": 1, "203.0.114.0/24": -1, "10.0.0.1": -1, "203.0.113.7/40": -1, "x": -1,
	} {
		require.Equal(t, want, rank(acl, "203.0.113.7"), acl)
	}
}

func TestFind(t *testing.T) {
	c := &client{Tunnels: []record{
		{LPort: "20001", RPort: "22", RHost: "", ACL: ""},
		{LPort: "20002", RPort: "22", RHost: "localhost", ACL: "203.0.113.7"},
		{LPort: "20003", RPort: "22", RHost: "10.0.0.5", ACL: "203.0.113.7"},
		{LPort: "20004", RPort: "80", RHost: "", ACL: "198.51.100.1"},
	}}
	require.Equal(t, number("20002"), find(c, "", 22, "203.0.113.7").LPort)
	require.Equal(t, number("20001"), find(c, "", 22, "192.0.2.1").LPort)
	require.Equal(t, number("20003"), find(c, "10.0.0.5", 22, "203.0.113.7").LPort)
	require.Nil(t, find(c, "10.0.0.6", 22, "203.0.113.7"))
	require.Nil(t, find(c, "", 80, "203.0.113.7"))
}

func TestOpen(t *testing.T) {
	t.Setenv("PROCY_CA_FILE", "")
	srv := fakeserver.New(t)
	a := srv.API()
	c := srv.Connect(a)
	c.Change(func() { c.Old = true })
	s := &api.Server{Host: srv.URL, Header: map[string][]string{"Authorization": {"Bearer session"}}}
	s4, err := ServerIPv4(s)
	require.NoError(t, err)
	tun, err := Open(t.Context(), s, s4, "p1", "pacs-gateway", "", 22)
	require.NoError(t, err)
	require.False(t, tun.Reused)
	require.Equal(t, "127.0.0.1", tun.Host)
	require.Equal(t, "127.0.0.1", tun.Address)
	d := c.Devices["p1"]
	require.Len(t, d.TunnelQ, 1)
	q := d.TunnelQ[0]
	require.Equal(t, "127.0.0.1", q.Get("acl"))
	require.Equal(t, "22", q.Get("remote"))
	require.Equal(t, "ssh", q.Get("scheme"))
	require.Equal(t, "5", q.Get("idle-timeout-minutes"))
	require.Equal(t, "tcp", q.Get("protocol"))

	again, err := Open(t.Context(), s, s4, "p1", "pacs-gateway", "", 22)
	require.NoError(t, err)
	require.True(t, again.Reused)
	require.Equal(t, tun.Port, again.Port)
	require.Len(t, d.TunnelQ, 1)

	_, err = Open(t.Context(), s, s4, "p1", "pacs-gateway", "10.0.0.5", 3389)
	require.NoError(t, err)
	q = d.TunnelQ[1]
	require.Equal(t, "10.0.0.5:3389", q.Get("remote"))
	require.Equal(t, "rdp", q.Get("scheme"))
	require.Equal(t, "60", q.Get("idle-timeout-minutes"))

	c.Change(func() { c.RefuseTunnel = "Tunnels are off in this organization." })
	_, err = Open(t.Context(), s, s4, "p1", "pacs-gateway", "", 8080)
	var e *Error
	require.ErrorAs(t, err, &e)
	require.Contains(t, e.Message, "Tunnels are off in this organization.")
	c.CloseAll()
}
