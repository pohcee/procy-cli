//go:build !windows

package cache

import "os"

const syncsAtOnce = 64 // they share the work

func makeSparse(*os.File) {}

func replaceFile(from, to string, _ bool) error { return os.Rename(from, to) }

// syncDir makes the names in a folder safe from a power cut.
func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil { //nolint:gosec // G304: our own folder
		_ = f.Sync()
		_ = f.Close()
	}
}
