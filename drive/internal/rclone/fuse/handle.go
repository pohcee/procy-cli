//go:build linux

package fuse

import (
	"context"
	"errors"
	"io"

	"bazil.org/fuse"
	fusefs "bazil.org/fuse/fs"

	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// FileHandle is an open file handle on a File
type FileHandle struct {
	h *vfs.Handle
}

// Check interface satisfied
var _ fusefs.HandleReader = (*FileHandle)(nil)

// Read from the file handle
func (fh *FileHandle) Read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse) error {
	data := resp.Data[:req.Size]
	n, err := fh.h.ReadAt(ctx, data, req.Offset)
	resp.Data = data[:n]
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return translateError(err)
}

// Check interface satisfied
var _ fusefs.HandleWriter = (*FileHandle)(nil)

// Write data to the file handle
func (fh *FileHandle) Write(ctx context.Context, req *fuse.WriteRequest, resp *fuse.WriteResponse) error {
	n, err := fh.h.WriteAt(ctx, req.Data, req.Offset)
	if err != nil {
		return translateError(err)
	}
	resp.Size = n
	return nil
}

var _ fusefs.HandleReleaser = (*FileHandle)(nil)

// Release is called when we are finished with the file handle
//
// It isn't called directly from userspace so the error is ignored by
// the kernel
func (fh *FileHandle) Release(context.Context, *fuse.ReleaseRequest) error {
	fh.h.Close()
	return nil
}
