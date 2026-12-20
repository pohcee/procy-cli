//go:build !windows

package people

import "io/fs"

// othersRead tells whether other users may read the file.
func othersRead(st fs.FileInfo) bool { return st.Mode().Perm()&0o044 != 0 }
