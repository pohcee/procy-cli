//go:build linux

// Package fuse mounts a vfs on Linux.
package fuse

import (
	"errors"
	"os/exec"

	"bazil.org/fuse"
	fusefs "bazil.org/fuse/fs"

	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// ErrNoFuse says what is missing.
var ErrNoFuse = errors.New("Linux needs FUSE 3 for this: install the package fuse3") //nolint:staticcheck // ST1005: a name

// Options of Mount
type Options struct {
	Name     string // shown as the source, in the output of mount and df
	ReadOnly bool
	// AllowOther lets all accounts of the computer use the drive, not only this one. FUSE allows it to root, and to
	// others if /etc/fuse.conf has user_allow_other. Files show as writable by their group then (0664, 0775).
	AllowOther bool
}

// Mount mounts the file system
//
// The mount point will be ready when this returns.
//
// returns an error, and an error channel for the serve process to
// report an error when fusermount is called.
func Mount(v *vfs.VFS, mountpoint string, o Options) (done <-chan error, unmount func() error, _ error) {
	if _, err := exec.LookPath("fusermount3"); err != nil {
		return nil, nil, ErrNoFuse
	}
	options := []fuse.MountOption{
		fuse.MaxReadahead(1 << 20),
		fuse.AsyncRead(),
		fuse.Subtype("procy"),
		fuse.FSName(o.Name),
	}
	if o.ReadOnly {
		options = append(options, fuse.ReadOnly())
	}
	if o.AllowOther {
		options = append(options, fuse.AllowOther())
	}
	c, err := fuse.Mount(mountpoint, options...)
	if err != nil {
		return nil, nil, err
	}
	filesys := newFS(v, o.ReadOnly)
	filesys.shared = o.AllowOther
	filesys.server = fusefs.New(c, nil)

	// Serve the mount point in the background returning error to errChan
	errChan := make(chan error, 1)
	go func() {
		err := filesys.server.Serve(filesys)
		closeErr := c.Close()
		if err == nil {
			err = closeErr
		}
		errChan <- err
	}()
	return errChan, func() error { return fuse.Unmount(mountpoint) }, nil
}
