//go:build windows

package winfsp

import (
	"context"
	"errors"
	"io"
	"path"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/winfsp/cgofuse/fuse"

	"github.com/pohcee/procy-cli/drive/internal/names"
	"github.com/pohcee/procy-cli/drive/internal/program"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

const fhUnset = ^uint64(0)

// FS represents the top level filing system
//
// Names are translated here: all that is behind has them as the device.
type FS struct {
	fuse.FileSystemBase
	vfs       *vfs.VFS
	readOnly  bool
	ready     chan struct{}
	mu        sync.Mutex // to protect the below
	handles   []*vfs.Handle
	destroyed atomic.Bool
}

func newFS(v *vfs.VFS, readOnly bool) *FS {
	return &FS{vfs: v, readOnly: readOnly, ready: make(chan struct{})}
}

var bg = context.Background()

// asker tells the vfs which program asks. WinFsp knows it only when a file is opened, created, or renamed over another.
func asker() context.Context {
	_, _, pid := fuse.Getcontext()
	return vfs.As(bg, program.ID(pid))
}

// Open a handle returning an integer file handle
func (fsys *FS) openHandle(handle *vfs.Handle) (fh uint64) {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()
	for i, old := range fsys.handles {
		if old == nil {
			fsys.handles[i] = handle
			return uint64(i) //nolint:gosec // G115: an index
		}
	}
	fsys.handles = append(fsys.handles, handle)
	return uint64(len(fsys.handles) - 1) //nolint:gosec // G115: an index
}

// Get the handle for the file handle, and forget it if drop is set
func (fsys *FS) getHandle(fh uint64, drop bool) *vfs.Handle {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()
	if fh >= uint64(len(fsys.handles)) {
		return nil
	}
	h := fsys.handles[fh]
	if drop {
		fsys.handles[fh] = nil
	}
	return h
}

// lookup a Node given a path
func (fsys *FS) lookupNode(p string) (node *vfs.Node, errc int) {
	node, err := fsys.vfs.Lookup(bg, names.DecodePath(p))
	return node, translateError(err)
}

// lookup a parent Dir given a path returning the dir and the leaf
func (fsys *FS) lookupParentDir(filePath string) (leaf string, dir *vfs.Node, errc int) {
	parentDir, leaf := path.Split(filePath)
	dir, errc = fsys.lookupNode(parentDir)
	if errc == 0 && !dir.IsDir() {
		errc = -fuse.ENOTDIR
	}
	return names.Decode(leaf), dir, errc
}

// get a node from the path or from the fh if not fhUnset
func (fsys *FS) getNode(path string, fh uint64) (node *vfs.Node, errc int) {
	if h := fsys.getHandle(fh, false); h != nil {
		return h.Node(), 0
	}
	return fsys.lookupNode(path)
}

// stat fills up the stat block for Node
func (fsys *FS) stat(a *vfs.Attr, stat *fuse.Stat_t) {
	stat.Nlink = 1
	stat.Uid, stat.Gid = ^uint32(0), ^uint32(0)
	if a.Dir {
		stat.Mode = fuse.S_IFDIR | 0o777
	} else {
		stat.Mode = fuse.S_IFREG | 0o777
		stat.Size = a.Size
	}
	if a.ReadOnly || fsys.readOnly {
		stat.Mode &^= 0o222
	}
	t := fuse.NewTimespec(a.ModTime)
	stat.Atim, stat.Mtim, stat.Ctim, stat.Birthtim = t, t, t, t
	stat.Blksize = 512
	stat.Blocks = (a.Size + 511) / 512
}

// Init is called after the filesystem is ready
func (fsys *FS) Init() { close(fsys.ready) }

// Destroy is called when it is unmounted (note that depending on how
// the file system is terminated the file system may not receive the
// Destroy call).
func (fsys *FS) Destroy() { fsys.destroyed.Store(true) }

// Getattr reads the attributes for path
func (fsys *FS) Getattr(path string, stat *fuse.Stat_t, fh uint64) (errc int) {
	if h := fsys.getHandle(fh, false); h != nil { // its file may be replaced or deleted
		a := h.Attr()
		fsys.stat(&a, stat)
		return 0
	}
	node, errc := fsys.lookupNode(path)
	if errc == 0 {
		a := node.Attr()
		fsys.stat(&a, stat)
	}
	return errc
}

// Opendir opens path as a directory
func (fsys *FS) Opendir(path string) (errc int, fh uint64) {
	node, errc := fsys.lookupNode(path)
	if errc == 0 && !node.IsDir() {
		errc = -fuse.ENOTDIR
	}
	return errc, fhUnset
}

// Readdir reads the directory at dirPath
func (fsys *FS) Readdir(dirPath string, fill func(name string, stat *fuse.Stat_t, ofst int64) bool, _ int64, _ uint64) (errc int) {
	dir, errc := fsys.lookupNode(dirPath)
	if errc != 0 {
		return errc
	}
	items, err := dir.List(bg)
	if err != nil {
		return translateError(err)
	}

	// We have called host.SetCapReaddirPlus() so WinFsp will
	// use the full stat information - a Useful optimization on
	// Windows.
	//
	// NB we are using the first mode for readdir: The readdir
	// implementation ignores the offset parameter, and passes
	// zero to the filler function's offset. The filler function
	// will not return '1' (unless an error happens), so the whole
	// directory is read in a single readdir operation.
	fill(".", nil, 0)
	fill("..", nil, 0)
	for i := range items {
		name := names.Encode(items[i].Name)
		if len(syscall.StringToUTF16(name)) > 256 { //nolint:staticcheck // SA1019: there is no NUL
			continue
		}
		var stat fuse.Stat_t
		fsys.stat(&items[i], &stat)
		fill(name, &stat, 0)
	}
	return 0
}

// Releasedir finished reading the directory
func (fsys *FS) Releasedir(string, uint64) (errc int) { return 0 }

// Statfs reads overall stats on the filesystem
func (fsys *FS) Statfs(_ string, stat *fuse.Statfs_t) (errc int) {
	const blockSize = 4096
	total, free := fsys.vfs.Space(bg)
	stat.Blocks = uint64(total) / blockSize // Total data blocks in file system.
	stat.Bfree = uint64(free) / blockSize   // Free blocks in file system.
	stat.Bavail = stat.Bfree                // Free blocks in file system if you're not root.
	stat.Files = 1e9                        // Total files in file system.
	stat.Ffree = 1e9                        // Free files in file system.
	stat.Bsize = blockSize                  // Block size
	stat.Namemax = 255                      // Maximum file name length?
	stat.Frsize = blockSize                 // Fragment size, smallest addressable data size in the file system.
	return 0
}

func mode(flags int) vfs.Mode {
	return vfs.Mode{
		Write: flags&fuse.O_ACCMODE != fuse.O_RDONLY, Cut: flags&fuse.O_TRUNC != 0, End: flags&fuse.O_APPEND != 0,
		New: flags&fuse.O_EXCL != 0,
	}
}

// Open opens a file
func (fsys *FS) Open(path string, flags int) (errc int, fh uint64) {
	node, errc := fsys.lookupNode(path)
	if errc != 0 {
		return errc, fhUnset
	}
	handle, err := node.Open(asker(), mode(flags))
	if err != nil {
		return translateError(err), fhUnset
	}
	return 0, fsys.openHandle(handle)
}

// Create creates and opens a file.
func (fsys *FS) Create(filePath string, flags int, _ uint32) (errc int, fh uint64) {
	leaf, parentDir, errc := fsys.lookupParentDir(filePath)
	if errc != 0 {
		return errc, fhUnset
	}
	handle, err := parentDir.Create(asker(), leaf, mode(flags))
	if err != nil {
		return translateError(err), fhUnset
	}
	return 0, fsys.openHandle(handle)
}

// Truncate truncates a file to size
func (fsys *FS) Truncate(path string, size int64, fh uint64) (errc int) {
	if h := fsys.getHandle(fh, false); h != nil {
		return translateError(h.Truncate(bg, size))
	}
	node, errc := fsys.lookupNode(path)
	if errc != 0 {
		return errc
	}
	return translateError(node.Truncate(bg, size))
}

// Read data from file handle
func (fsys *FS) Read(_ string, buff []byte, ofst int64, fh uint64) (n int) {
	handle := fsys.getHandle(fh, false)
	if handle == nil {
		return -fuse.EBADF
	}
	n, err := handle.ReadAt(bg, buff, ofst)
	if err != nil && !errors.Is(err, io.EOF) {
		return translateError(err)
	}
	return n
}

// Write data to file handle
func (fsys *FS) Write(_ string, buff []byte, ofst int64, fh uint64) (n int) {
	handle := fsys.getHandle(fh, false)
	if handle == nil {
		return -fuse.EBADF
	}
	n, err := handle.WriteAt(bg, buff, ofst)
	if err != nil {
		return translateError(err)
	}
	return n
}

// Flush flushes an open file descriptor or path
func (fsys *FS) Flush(string, uint64) (errc int) { return 0 }

// Release closes the file if still open
func (fsys *FS) Release(_ string, fh uint64) (errc int) {
	if h := fsys.getHandle(fh, true); h != nil {
		h.Close()
	}
	return 0
}

// Unlink removes a file.
func (fsys *FS) Unlink(filePath string) (errc int) {
	leaf, parentDir, errc := fsys.lookupParentDir(filePath)
	if errc != 0 {
		return errc
	}
	return translateError(parentDir.Remove(bg, leaf))
}

// Mkdir creates a directory.
func (fsys *FS) Mkdir(dirPath string, _ uint32) (errc int) {
	leaf, parentDir, errc := fsys.lookupParentDir(dirPath)
	if errc != 0 {
		return errc
	}
	_, err := parentDir.Mkdir(bg, leaf)
	return translateError(err)
}

// Rmdir removes a directory
func (fsys *FS) Rmdir(dirPath string) (errc int) { return fsys.Unlink(dirPath) }

// Rename renames a file.
func (fsys *FS) Rename(oldPath string, newPath string) (errc int) {
	leaf, dir, errc := fsys.lookupParentDir(oldPath)
	if errc != 0 {
		return errc
	}
	newLeaf, newDir, errc := fsys.lookupParentDir(newPath)
	if errc != 0 {
		return errc
	}
	return translateError(dir.Rename(asker(), leaf, newDir, newLeaf, true))
}

// Windows sometimes seems to send times that are the epoch which is
// 1601-01-01 +/- timezone so filter out times that are earlier than
// this.
var invalidDateCutoff = time.Date(1601, 1, 2, 0, 0, 0, 0, time.UTC)

// Utimens changes the access and modification times of a file.
func (fsys *FS) Utimens(path string, tmsp []fuse.Timespec) (errc int) {
	return fsys.Utimens3(path, tmsp, fhUnset)
}

// Utimens3 is Utimens for a file that may be open.
func (fsys *FS) Utimens3(path string, tmsp []fuse.Timespec, fh uint64) (errc int) {
	var file interface {
		Attr() vfs.Attr
		SetTime(ctx context.Context, t time.Time) error
	}
	if h := fsys.getHandle(fh, false); h != nil {
		file = h
	} else if file, errc = fsys.lookupNode(path); errc != 0 {
		return errc
	}
	if len(tmsp) < 2 {
		return 0
	}
	t := tmsp[1].Time()
	if t.Before(invalidDateCutoff) || t.Equal(file.Attr().ModTime) {
		return 0
	}
	return translateError(file.SetTime(bg, t))
}

// Fsync synchronizes file contents. They are safe on this computer then; the device gets them soon.
func (fsys *FS) Fsync(_ string, _ bool, fh uint64) (errc int) {
	if h := fsys.getHandle(fh, false); h != nil {
		return translateError(h.Sync())
	}
	return 0
}

// Chmod changes the permission bits of a file.
func (fsys *FS) Chmod(string, uint32) (errc int) { return 0 }

// Chown changes the owner and group of a file.
func (fsys *FS) Chown(string, uint32, uint32) (errc int) { return 0 }

// Access checks file access permissions.
func (fsys *FS) Access(path string, mask uint32) (errc int) {
	if mask&fuse.DELETE_OK == 0 {
		return 0
	}
	// WinFsp tells nobody when Unlink fails.
	return translateError(fsys.vfs.MayRemove(bg, names.DecodePath(path)))
}

// Fsyncdir synchronizes directory contents. All changes of folders are on the device already.
func (fsys *FS) Fsyncdir(string, bool, uint64) (errc int) { return 0 }

// Getpath allows a case-insensitive file system to report the correct case of
// a file path.
func (fsys *FS) Getpath(path string, fh uint64) (errc int, normalisedPath string) {
	node, errc := fsys.getNode(path, fh)
	if errc != 0 {
		return errc, ""
	}
	return 0, "/" + names.EncodePath(node.Path())
}

// What WinFsp knows; it takes all else for a lack of rights.
var codes = map[syscall.Errno]int{
	syscall.ENOENT: fuse.ENOENT, syscall.EEXIST: fuse.EEXIST, syscall.EACCES: fuse.EACCES, syscall.EROFS: fuse.EROFS,
	syscall.ENOTEMPTY: fuse.ENOTEMPTY, syscall.EISDIR: fuse.EISDIR, syscall.ENOTDIR: fuse.ENOTDIR, syscall.EBUSY: fuse.EBUSY,
	syscall.ENOSPC: fuse.ENOSPC, syscall.EINVAL: fuse.EINVAL, syscall.ENAMETOOLONG: fuse.ENAMETOOLONG, syscall.EINTR: fuse.EINTR,
}

// translateError makes of an error what WinFsp wants
func translateError(err error) (errc int) {
	if err == nil {
		return 0
	}
	if c, ok := codes[vfs.Errno(err)]; ok {
		return -c
	}
	return -fuse.EIO
}

// Make sure interfaces are satisfied
var (
	_ fuse.FileSystemInterface = (*FS)(nil)
	_ fuse.FileSystemGetpath   = (*FS)(nil)
	_ fuse.FileSystemUtimens3  = (*FS)(nil)
)
