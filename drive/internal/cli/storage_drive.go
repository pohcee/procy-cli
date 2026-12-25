//go:build (linux && (amd64 || arm64)) || windows

package cli

import (
	"context"
	"log/slog"

	"github.com/pohcee/procy-cli/drive/internal/clouddrive"
)

// storageDrive is procy storage drive: one cloud drive, for rport, which talks to it on stdin and stdout.
func (a *app) storageDrive(ctx context.Context) error {
	return clouddrive.Run(ctx, a.in, a.out, clouddrive.Env{Log: slog.New(slog.NewTextHandler(a.err, nil))})
}
