//go:build !windows

package cache

import "os"

const flushesAtOnce = 16 // they share the work

// flushFile writes a file to the disk. It is safe from a power cut after the next syncDisk.
func flushFile(f *os.File) error { return f.Sync() }

func syncDisk(string) error { return nil } // flushFile does it

func makeSparse(*os.File) {}

func replaceFile(from, to string, _ bool) error { return os.Rename(from, to) }

// syncDir makes the names in a folder safe from a power cut.
func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil { //nolint:gosec // G304: our own folder
		_ = f.Sync()
		_ = f.Close()
	}
}
