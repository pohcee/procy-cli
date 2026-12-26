//go:build linux

package fuse

import (
	"context"
	"syscall"

	"bazil.org/fuse"
	fusefs "bazil.org/fuse/fs"

	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// File represents a file
type File struct {
	n    *vfs.Node
	fsys *FS
}

// Check interface satisfied
var _ fusefs.Node = (*File)(nil)

// Attr fills out the attributes for the file
func (f *File) Attr(_ context.Context, a *fuse.Attr) error {
	f.fsys.attr(f.n, a)
	return nil
}

// Check interface satisfied
var _ fusefs.NodeSetattrer = (*File)(nil)

// Setattr handles attribute changes from FUSE. Currently supports ModTime and Size only
func (f *File) Setattr(ctx context.Context, req *fuse.SetattrRequest, resp *fuse.SetattrResponse) error {
	ctx = by(ctx, &req.Header)
	truncate := f.n.Truncate
	if req.Valid.Handle() { // ftruncate, also of a file that was replaced or deleted
		truncate = f.n.TruncateOpen
	}
	var err error
	if req.Valid.Size() {
		err = truncate(ctx, int64(req.Size)) //nolint:gosec // G115: Linux has no larger files
	}
	if err == nil {
		err = f.fsys.setTime(ctx, f.n, req)
	}
	f.fsys.attr(f.n, &resp.Attr)
	return translateError(err)
}

// Check interface satisfied
var _ fusefs.NodeOpener = (*File)(nil)

func mode(flags fuse.OpenFlags) vfs.Mode {
	return vfs.Mode{Write: !flags.IsReadOnly(), Cut: flags&fuse.OpenTruncate != 0, End: flags&fuse.OpenAppend != 0}
}

// Open the file for read or write
func (f *File) Open(ctx context.Context, req *fuse.OpenRequest, _ *fuse.OpenResponse) (fusefs.Handle, error) {
	h, err := f.n.Open(by(ctx, &req.Header), mode(req.Flags))
	if err != nil {
		return nil, translateError(err)
	}
	return &FileHandle{h}, nil
}

// Check interface satisfied
var _ fusefs.NodeFsyncer = (*File)(nil)

// Fsync the file. It is safe on this computer then; the device gets it soon.
func (f *File) Fsync(context.Context, *fuse.FsyncRequest) error { return translateError(f.n.Sync()) }

var _ fusefs.NodePoller = (*File)(nil)

// Poll: as FileHandle.Poll.
func (f *File) Poll(context.Context, *fuse.PollRequest, *fuse.PollResponse) error {
	return syscall.ENOSYS
}
