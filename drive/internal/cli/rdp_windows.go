package cli

import (
	"context"
	"os/exec"
)

// remoteDesktop runs Remote Desktop Connection. It returns when its window is closed.
func remoteDesktop(ctx context.Context, address string) error {
	return exec.CommandContext(ctx, "mstsc.exe", "/v:"+address).Run()
}
