// Package secret keeps secrets in files: on Linux readable for the user only, as the procy commands do, on Windows
// encrypted so that only this user can read them.
package secret

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Read returns what Write wrote.
func Read(path string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: our own files
	if err != nil {
		return nil, err
	}
	return unprotect(b)
}

// Write replaces a file in one step.
func Write(path string, b []byte) error {
	b, err := protect(b)
	if err != nil {
		return err
	}
	return WritePlain(path, b)
}

// WritePlain is Write for what isn't a secret. The file is readable for the user only anyway.
func WritePlain(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".new-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("can't write %s: %w", path, err)
	}
	return nil
}
