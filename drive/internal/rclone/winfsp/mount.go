//go:build windows

// Package winfsp mounts a vfs on Windows, with WinFsp.
package winfsp

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/sys/windows"

	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// ErrNoWinFsp says what is missing.
var ErrNoWinFsp = errors.New("WinFsp isn't installed")

// Options of Mount
type Options struct {
	Name     string // shown as the share; a single name, without characters that Windows doesn't have in names
	ReadOnly bool
}

// waitFor runs fn() until it returns true or the timeout expires
func waitFor(fn func() bool) (ok bool) {
	const totalWait = 10 * time.Second
	const individualWait = 10 * time.Millisecond
	for range int(totalWait / individualWait) {
		ok = fn()
		if ok {
			return ok
		}
		time.Sleep(individualWait)
	}
	return false
}

// Mount mounts the file system at mountpoint: a drive letter such as "P:", which shows as a network drive, or the full
// path of a folder that isn't there yet, which WinFsp makes (and takes away again) and which shows as a disk: WinFsp
// takes a volume prefix only at a drive letter.
//
// The mount point will be ready when this returns.
//
// returns an error, and an error channel for the serve process to
// report an error when it is unmounted.
func Mount(v *vfs.VFS, mountpoint string, o Options) (done <-chan error, unmount func() error, _ error) {
	// No DLL of the folder that the program is in, which may be the one for downloads.
	_ = windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	fsys := newFS(v, o.ReadOnly)
	host := fuse.NewFileSystemHost(fsys)
	host.SetCapReaddirPlus(true)
	host.SetCapCaseInsensitive(true)
	host.SetCapDeleteAccess(true)
	options := []string{"-o", "attr_timeout=1", "-o", "uid=-1", "-o", "gid=-1", "--FileSystemName=procy"}
	if len(mountpoint) <= 3 {
		// A drive letter shows as a network drive. WinFsp mounts a network file system only at a letter: a folder
		// gets a disk file system (with the prefix it refuses the folder, STATUS_NETWORK_ACCESS_DENIED).
		options = append(options, `--VolumePrefix=\procy\`+o.Name)
	}

	// Serve the mount point in the background returning error to errChan
	errChan := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				if strings.Contains(fmt.Sprint(r), "cannot find winfsp") {
					errChan <- ErrNoWinFsp
					return
				}
				errChan <- fmt.Errorf("mount failed: %v", r)
			}
		}()
		var err error
		if !host.Mount(mountpoint, options) {
			err = errors.New("WinFsp can't mount the drive")
		}
		errChan <- err
	}()

	unmount = func() error {
		if !fsys.destroyed.Load() && !host.Unmount() {
			return errors.New("WinFsp can't unmount the drive")
		}
		waitFor(func() bool {
			_, err := os.Stat(mountpoint + `\`)
			return err != nil
		})
		return nil
	}

	// Wait for the filesystem to become ready, checking the file
	// system didn't blow up before starting
	select {
	case err := <-errChan:
		if err == nil {
			err = errors.New("WinFsp ended at once")
		}
		return nil, nil, err
	case <-fsys.ready:
	}

	// Wait for the mount point to be available
	// On Windows the Init signal comes slightly before the mount is ready
	if !waitFor(func() bool {
		_, err := os.Stat(mountpoint + `\`)
		return err == nil
	}) {
		_ = unmount()
		return nil, nil, errors.New("the drive didn't appear")
	}
	return errChan, unmount, nil
}
