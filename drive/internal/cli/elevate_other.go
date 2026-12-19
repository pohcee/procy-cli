//go:build !windows

package cli

import (
	"bytes"
	"context"
	"errors"
)

// elevateWindows asks Windows to run procy as administrator; only on Windows.
var elevateWindows = func(context.Context, string, []string, *bytes.Buffer) (int, error) {
	return 0, errors.New("only Windows asks for elevation")
}
