//go:build !windows

package cli

import (
	"context"
	"errors"
	"io"
)

var errOnlyWindows = errors.New("only Windows asks for elevation")

// elevateWindows asks Windows to run procy as administrator; only on Windows.
var elevateWindows = func(context.Context, string, []string, io.Writer) (int, error) { return 0, errOnlyWindows }

func openElevatedOutput(string) (io.WriteCloser, error) { return nil, errOnlyWindows }
