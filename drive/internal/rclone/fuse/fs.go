// FUSE main Fs

//go:build linux

package fuse

import (
	"context"
	"os"
	"sync"

	"bazil.org/fuse"
	fusefs "bazil.org/fuse/fs"

	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// FS represents the top level filing system
type FS struct {
	vfs      *vfs.VFS
	server   *fusefs.Server
	uid, gid uint32
	readOnly bool
	shared   bool       // Options.AllowOther
	mu       sync.Mutex // for the Aux of nodes
}

// Check interface satisfied
var _ fusefs.FS = (*FS)(nil)

func newFS(v *vfs.VFS, readOnly bool) *FS {
	return &FS{vfs: v, uid: uint32(os.Getuid()), gid: uint32(os.Getgid()), readOnly: readOnly} //nolint:gosec // G115: ids
}

// node returns the fuse node for a vfs one, which must always be the same
func (f *FS) node(n *vfs.Node) fusefs.Node {
	f.mu.Lock()
	defer f.mu.Unlock()
	if x, ok := n.Aux.(fusefs.Node); ok {
		return x
	}
	var x fusefs.Node
	if n.IsDir() {
		x = &Dir{n, f}
	} else {
		x = &File{n, f}
	}
	n.Aux = x
	return x
}

// Root returns the root node
func (f *FS) Root() (fusefs.Node, error) { return f.node(f.vfs.Root()), nil }

// Check interface satisfied
var _ fusefs.FSStatfser = (*FS)(nil)

// Statfs is called to obtain file system metadata.
// It should write that data to resp.
func (f *FS) Statfs(ctx context.Context, _ *fuse.StatfsRequest, resp *fuse.StatfsResponse) error {
	const blockSize = 4096
	total, free := f.vfs.Space(ctx)
	resp.Blocks = uint64(total) / blockSize // Total data blocks in file system.
	resp.Bfree = uint64(free) / blockSize   // Free blocks in file system.
	resp.Bavail = resp.Bfree                // Free blocks in file system if you're not root.
	resp.Files = 1e9                        // Total files in file system.
	resp.Ffree = 1e9                        // Free files in file system.
	resp.Bsize = blockSize                  // Block size
	resp.Namelen = 255                      // Maximum file name length?
	resp.Frsize = blockSize                 // Fragment size, smallest addressable data size in the file system.
	return nil
}

// translateError makes of an error what a program gets
func translateError(err error) error {
	if err == nil {
		return nil
	}
	return fuse.Errno(vfs.Errno(err))
}
