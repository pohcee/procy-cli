package cli

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestByName(t *testing.T) {
	for argv0, want := range map[string]string{
		"/home/jo/.local/bin/procy-ssh": "ssh", "procy-tunnel.sh": "tunnel", "procy-clients.exe": "clients", "./procy-mounts": "mounts",
		"procy": "", "/usr/local/bin/procy": "", "procy.exe": "", "procy-drive": "", "procy-linux-amd64": "", "procy-windows-amd64.exe": "",
		"procy-login": "", "rport": "", "rport-rdp": "",
	} {
		command, legacy := byName(argv0)
		require.Equal(t, want, command, argv0)
		require.False(t, legacy, argv0)
	}
	for _, c := range legacyNames {
		command, legacy := byName("/usr/bin/rport-" + c)
		require.Equal(t, c, command)
		require.True(t, legacy)
	}
}
