package cli

import (
	"encoding/json"
	"flag"
	"github.com/pohcee/procy-server/share/switches"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

var update = flag.Bool("update", false, "write the golden files")

func procyStatus(args ...string) (string, int) {
	return procy(append([]string{"status"}, args...)...)
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "status", name+".golden")
	if *update {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), got)
}

func onComputer(t *testing.T, name string) {
	old := hostname
	hostname = func() (string, error) { return name, nil }
	t.Cleanup(func() { hostname = old })
}

// signedInAs stores a session as procy login does, for a server that must not be asked anything.
func signedInAs(t *testing.T) {
	never := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("procy status --switches asked the server")
	}))
	t.Cleanup(never.Close)
	_, err := auth.SaveSession(&auth.Session{Version: 1, Host: strings.TrimPrefix(never.URL, "http://"), Username: "jason", Token: "t",
		Org: "o1", Default: "o1", Orgs: []auth.Org{{ID: "o1", Name: "Acme"}},
		Expires: time.Date(2027, 1, 18, 12, 0, 0, 0, time.UTC).Unix()})
	require.NoError(t, err)
}

func hostOf(t *testing.T) string {
	s, err := auth.ReadSession()
	require.NoError(t, err)
	return s.Host
}

func TestStatusLaptopSignedIn(t *testing.T) {
	d := onDevice(t, "linux")
	onComputer(t, "jason-laptop")
	signedInAs(t)
	out, code := procyStatus("--switches")
	require.Equal(t, 0, code, out)
	golden(t, "laptop", strings.ReplaceAll(out, hostOf(t), "procy.example"))
	require.Empty(t, d.Calls(), "no device files, no service manager")
}

func TestStatusDevice(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	onComputer(t, "pacs-gateway")
	d.Install(t, "systemd", "0.30.3")
	d.Write(t, "/var/lib/rport-update/status.json", lastUpdate, 0o644)
	out, code := procyStatus("--switches")
	require.Equal(t, 0, code, out)
	golden(t, "device", out)
}

func TestStatusDeviceAsUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	d := onDevice(t, "linux")
	onComputer(t, "pacs-gateway")
	d.Install(t, "systemd", "0.30.3")
	d.Write(t, "/var/lib/rport-update/status.json", lastUpdate, 0o644)
	require.NoError(t, os.Chmod(d.System.Path("/etc/rport/rport.conf"), 0o000))
	out, code := procyStatus("--switches")
	require.Equal(t, 0, code, out)
	golden(t, "device-user", out)
	out, code = procyStatus("--switches", "--json")
	require.Equal(t, 0, code, out)
	var j map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &j))
	require.Equal(t, "partial", j["details"])
	require.Nil(t, j["be_managed"].(map[string]any)["on"])
}

// A user who can't read rport.conf gets the switches the client wrote itself, of the installed version only.
func TestStatusDeviceAsUserFromTheClientsReport(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	d := onDevice(t, "linux")
	onComputer(t, "pacs-gateway")
	d.Install(t, "systemd", "0.30.3")
	require.NoError(t, os.Chmod(d.System.Path("/etc/rport/rport.conf"), 0o000))
	report := func(version string) {
		b, err := switches.NewReport(switches.Device{Paired: true, Server: "https://connect.procy.example", Commands: true}, version).JSON()
		require.NoError(t, err)
		d.Write(t, "/var/lib/rport/"+switches.ReportFile, string(b), 0o644)
	}
	status := func() map[string]any {
		out, code := procyStatus("--switches", "--json")
		require.Equal(t, 0, code, out)
		var j map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &j))
		return j
	}

	report("0.30.3")
	j := status()
	require.NotEqual(t, "partial", j["details"], j)
	require.Equal(t, true, j["be_managed"].(map[string]any)["on"], j)

	// a report of another version is old: partial again
	report("0.30.2")
	j = status()
	require.Equal(t, "partial", j["details"], j)
	require.Nil(t, j["be_managed"].(map[string]any)["on"])
}

func TestStatusBoth(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	onComputer(t, "pacs-gateway")
	signedInAs(t)
	d.Install(t, "systemd", "0.30.3")
	out, code := procyStatus("--switches")
	require.Equal(t, 0, code, out)
	golden(t, "both", strings.ReplaceAll(out, hostOf(t), "procy.example"))
}

func TestStatusNeverShowsSecret(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	for _, conf := range []string{fakedevice.PairedConf, strings.Replace(fakedevice.PairedConf, `"ci_abc:SECRET-PASSWORD"`, `"ci_abc:SECRET-PASSWORD`, 1)} {
		d.Write(t, "/etc/rport/rport.conf", conf, 0o640)
		for _, args := range [][]string{{"--switches"}, {"--switches", "--json"}} {
			out, _ := procyStatus(args...)
			require.NotContains(t, out, "SECRET", args)
		}
		for _, args := range [][]string{{"status"}, {"status", "--json"}} {
			out, _ := service(args...)
			require.NotContains(t, out, "SECRET", args)
		}
	}
	out, _ := procyStatus("--switches")
	require.Contains(t, out, "line 3", "a broken config says where")
}

func TestStatusJSON(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	onComputer(t, "pacs-gateway")
	d.Install(t, "systemd", "0.30.3")
	d.Write(t, "/var/lib/rport-update/status.json", lastUpdate, 0o644)
	out, code := procyStatus("--switches", "--json")
	require.Equal(t, 0, code, out)
	var j struct {
		Computer   string `json:"computer"`
		ConnectOut struct {
			On    bool `json:"on"`
			Doors int  `json:"doors"`
		} `json:"connect_out"`
		Accept struct {
			On     bool `json:"on"`
			Device struct {
				ID, Name, Server string
			} `json:"device"`
			Service          string          `json:"service"`
			TunnelAllowed    []string        `json:"tunnel_allowed"`
			AcceptFromServer json.RawMessage `json:"accept_from_server"`
			AcceptPeople     json.RawMessage `json:"accept_people"`
		} `json:"accept_connections"`
		Managed struct {
			On, Commands, Scripts, FileReception *bool
		} `json:"be_managed"`
		Client     struct{ Version, Path, Manager string } `json:"client"`
		LastUpdate map[string]string                       `json:"last_update"`
		Details    string                                  `json:"details"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &j), out)
	require.Equal(t, "pacs-gateway", j.Computer)
	require.False(t, j.ConnectOut.On)
	require.True(t, j.Accept.On)
	require.Equal(t, "https://connect.procy.example", j.Accept.Device.Server)
	require.Equal(t, "running", j.Accept.Service)
	require.Equal(t, []string{"127.0.0.1:22", "127.0.0.1:11112"}, j.Accept.TunnelAllowed)
	require.Equal(t, "null", string(j.Accept.AcceptFromServer))
	require.Equal(t, "null", string(j.Accept.AcceptPeople))
	require.True(t, *j.Managed.On)
	require.Equal(t, "0.30.3", j.Client.Version)
	require.Equal(t, "success", j.LastUpdate["status"])
	require.Equal(t, "full", j.Details)
	for _, key := range []string{`"computer"`, `"connect_out"`, `"host"`, `"user"`, `"org"`, `"until"`, `"doors"`, `"accept_connections"`,
		`"device"`, `"service"`, `"tunnel_allowed"`, `"accept_from_server"`, `"accept_people"`, `"be_managed"`, `"commands"`,
		`"scripts"`, `"file_reception"`, `"client"`, `"manager"`, `"last_update"`, `"details"`} {
		require.Contains(t, out, key)
	}
}

// procy status without --switches is today's procy status: the server's status, as procy-status.sh prints it.
func TestStatusServer(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	want := "{\n  \"capabilities\": {\n    \"drives\": true\n  }\n}\n"
	out, code := procyStatus()
	require.Equal(t, 0, code, out)
	require.Equal(t, want, out)
	out, code = procyStatus("--server")
	require.Equal(t, 0, code, out)
	require.Equal(t, want, out)
	_, code = procyStatus("--server", "--switches")
	require.Equal(t, 2, code)
}

func TestStatusNoServerCall(t *testing.T) {
	onDevice(t, "linux")
	onComputer(t, "x")
	out, code := procyStatus("--switches")
	require.Equal(t, 0, code, out)
	require.Contains(t, out, "Nobody is signed in to Procy here.")
	signedInAs(t) // fails the test if the server is asked
	_, code = procyStatus("--switches", "--json")
	require.Equal(t, 0, code)
}

func TestServiceStatusShowsSwitches(t *testing.T) {
	d := onDevice(t, "linux")
	d.Admin = true
	d.Install(t, "systemd", "0.30.3")
	out := serviceOK(t, "status")
	require.Contains(t, out, "  Accept connections   on ")
	require.Contains(t, out, "  Be managed           on    Commands on, scripts off, file reception on.")
	out = serviceOK(t, "status", "--json")
	require.Contains(t, out, `"be_managed"`)
}
