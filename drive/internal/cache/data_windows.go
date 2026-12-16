package cache

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const flushesAtOnce = 1

var ntFlush = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtFlushBuffersFileEx")

// flushFile writes a file to the disk. It is safe from a power cut after the next syncDisk.
func flushFile(f *os.File) error {
	const noSync = 2 // the disk itself may still keep it in its cache
	var status windows.IO_STATUS_BLOCK
	if r, _, _ := ntFlush.Call(f.Fd(), noSync, 0, 0, uintptr(unsafe.Pointer(&status))); r == 0 { //nolint:gosec // G103: the API
		return nil
	}
	return f.Sync() // a file system that can't do this
}

// syncDisk has the disk write what it has in its cache, through a file that was just written.
func syncDisk(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // G304: our own folder
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// makeSparse keeps Windows from filling a large file with zeros when only its end is read.
func makeSparse(f *os.File) {
	var n uint32
	_ = windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
}

// replaceFile renames a file. With sync it returns when the new name is on the disk.
func replaceFile(from, to string, sync bool) error {
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	flags := uint32(windows.MOVEFILE_REPLACE_EXISTING)
	if sync {
		flags |= windows.MOVEFILE_WRITE_THROUGH
	}
	if err := windows.MoveFileEx(a, b, flags); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

func syncDir(string) {} // replaceFile does it
