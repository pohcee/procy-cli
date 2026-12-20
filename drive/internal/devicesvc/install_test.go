package devicesvc_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/fakedevice"
)

func TestScriptCmd(t *testing.T) {
	l := fakedevice.New(t, "linux").System
	require.Equal(t, "sh /tmp/x.sh -n -m", l.ScriptCmd(false, "/tmp/x.sh", "-n", "-m").String())
	w := fakedevice.New(t, "windows").System
	require.Equal(t, `powershell -NoProfile -ExecutionPolicy Bypass -File C:\x.ps1 -m`, w.ScriptCmd(false, `C:\x.ps1`, "-m").String())
	require.Equal(t, `powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File C:\x.ps1 -m`, w.ScriptCmd(true, `C:\x.ps1`, "-m").String())
	for goos, want := range map[string]bool{"linux": true, "windows": true, "darwin": false, "freebsd": false} {
		require.Equal(t, want, fakedevice.New(t, goos).System.HasInstaller(), goos)
	}
}
