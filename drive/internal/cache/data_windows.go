package cache

import (
	"os"

	"golang.org/x/sys/windows"
)

// makeSparse keeps Windows from filling a large file with zeros when only its end is read.
func makeSparse(f *os.File) {
	var n uint32
	_ = windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
}
