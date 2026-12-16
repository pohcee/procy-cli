package cache

import (
	"os"

	"golang.org/x/sys/windows"
)

// While NTFS syncs one file, whatever else makes or renames files has to wait. Several at once take as long as one after
// the other, and programs wait up to ten times as long for each new file.
const syncsAtOnce = 1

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
