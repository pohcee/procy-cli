package people

import "io/fs"

// othersRead: the mode says nothing on Windows, where the folder is the person's own.
func othersRead(fs.FileInfo) bool { return false }
