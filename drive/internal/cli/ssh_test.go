package cli

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
)

func TestProxyCommandWindows(t *testing.T) {
	got := proxyCommand("windows", []string{`C:\Program Files\Procy\procy.exe`, "--org", "Acme Inc", "connect", "--stdio",
		"--scheme", "ssh", "--", "c1", "22"})
	require.Equal(t, `"C:\Program Files\Procy\procy.exe" --org "Acme Inc" connect --stdio --scheme ssh -- c1 22`, got)
	require.Equal(t, `"100%% \"x\""`, proxyCommand("windows", []string{`100% "x"`}), "% is doubled for ssh, quotes escaped")
	require.Equal(t, `"a b\\"`, windowsQuote(`a b\`), "a trailing backslash before the closing quote is doubled")
	require.Equal(t, `"a b\\\"c"`, windowsQuote(`a b\"c`))
}

func TestProxyCommandPosix(t *testing.T) {
	got := proxyCommand("linux", []string{"/opt/my procy/procy-drive", "connect", "--", "it's", "22"})
	require.Equal(t, `'/opt/my procy/procy-drive' 'connect' '--' 'it'\''s' '22'`, got)
	if runtime.GOOS == "windows" {
		return
	}
	// sh reads it back as the words it was made of (after ssh has made %% into %)
	out, err := exec.Command("sh", "-c", "printf '<%s>' "+strings.ReplaceAll( //nolint:gosec // the command under test
		proxyCommand("linux", []string{"a b", "it's", `x"y`, "100%"}), "%%", "%")).Output()
	require.NoError(t, err)
	require.Equal(t, `<a b><it's><x"y><100%>`, string(out))
}

func TestRemotePath(t *testing.T) {
	for _, c := range []struct {
		in, dev, path string
		remote        bool
	}{
		{"web-01:/tmp/x", "web-01", "/tmp/x", true},
		{"pc:C:\\Data", "pc", "C:\\Data", true},
		{`C:\Users\jo\report.pdf`, "", "", false},
		{"C:/Users/jo", "", "", false},
		{`.\report.pdf`, "", "", false},
		{"report.pdf", "", "", false},
		{"-x:/tmp", "-x", "/tmp", true},
	} {
		dev, path, remote := remotePath(c.in)
		require.Equal(t, c.remote, remote, c.in)
		require.Equal(t, c.dev+"|"+c.path, dev+"|"+path, c.in)
	}
}

func TestDeviceCommandsHelp(t *testing.T) {
	setup(t)
	for name := range (&app{}).deviceCommands() {
		require.Contains(t, usageDevices, "  "+name+" ", "the list for the help has %s", name)
		require.Contains(t, ok(t, "help", name), "Usage: procy "+name)
		require.Contains(t, ok(t, name, "--help"), "Usage: procy "+name)
	}
}

// ssh.exe may run the ProxyCommand through cmd.exe, which reads & | ^ % < > " whatever the quotes: a device id of
// the server, or an option, with one of them is refused.
func TestProxySafe(t *testing.T) {
	require.NoError(t, proxySafe("windows", "c1-a.b_C", auth.Choice{Org: "Acme Inc", Profile: "work", Host: "procy.sh"}))
	require.NoError(t, proxySafe("linux", "c1", auth.Choice{Org: "A&B"}), "sh reads its quotes")
	for _, id := range []string{"c1&calc", "c1|x", "c 1", "c1\"", "%PATH%", "", "c1\n"} {
		for _, goos := range []string{"windows", "linux"} {
			err := proxySafe(goos, id, auth.Choice{})
			require.ErrorContains(t, err, "device id", "%s %q", goos, id)
		}
	}
	for _, v := range []string{"A&B", "a|b", "a^b", "100%", "a<b", "a>b", `a"b`} {
		for _, c := range []auth.Choice{{Org: v}, {Profile: v}, {Host: v}} {
			err := proxySafe("windows", "c1", c)
			require.ErrorContains(t, err, "can't be used", "%+v", c)
		}
	}
}
