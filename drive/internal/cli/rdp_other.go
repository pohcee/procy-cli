//go:build !windows

package cli

import (
	"context"
	"errors"
)

// remoteDesktop is for Windows: elsewhere procy rdp of the procy command opens this computer's own program.
func remoteDesktop(context.Context, string) error {
	return errors.New("this procy rdp is for Windows; on Linux and macOS, use procy rdp of the procy command")
}
