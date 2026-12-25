//go:build linux

package fuse

import (
	"context"
	"os"
	"syscall"
	"time"

	"bazil.org/fuse"
	fusefs "bazil.org/fuse/fs"

	"github.com/pohcee/procy-cli/drive/internal/program"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// attrValid is how long Linux may believe what it was told about a file
const attrValid = time.Second

// by tells the vfs which program asks
func by(ctx context.Context, h *fuse.Header) context.Context {
	return vfs.As(ctx, program.ID(int(h.Pid)))
}

// Dir represents a directory entry
type Dir struct {
	n    *vfs.Node
	fsys *FS
}

func (f *FS) attr(n *vfs.Node, a *fuse.Attr) {
	x := n.Attr()
	a.Valid = attrValid
	a.Uid, a.Gid = f.uid, f.gid
	a.Mtime, a.Ctime, a.Atime = x.ModTime, x.ModTime, x.ModTime
	if x.Dir {
		a.Mode = os.ModeDir | 0o755
	} else {
		a.Mode = 0o644
		a.Size = uint64(x.Size) //nolint:gosec // G115: never negative
		a.Blocks = (a.Size + 511) / 512
	}
	if f.shared {
		a.Mode |= 0o020
	}
	if x.ReadOnly || f.readOnly {
		a.Mode &^= 0o222
	}
}

// Check interface satisfied
var _ fusefs.Node = (*Dir)(nil)

// Attr updates the attributes of a directory
func (d *Dir) Attr(_ context.Context, a *fuse.Attr) error {
	d.fsys.attr(d.n, a)
	return nil
}

// Check interface satisfied
var _ fusefs.NodeSetattrer = (*Dir)(nil)

// Setattr handles attribute changes from FUSE. Currently supports ModTime only.
func (d *Dir) Setattr(ctx context.Context, req *fuse.SetattrRequest, resp *fuse.SetattrResponse) error {
	err := d.fsys.setTime(by(ctx, &req.Header), d.n, req)
	d.fsys.attr(d.n, &resp.Attr)
	return translateError(err)
}

func (f *FS) setTime(ctx context.Context, n *vfs.Node, req *fuse.SetattrRequest) error {
	if req.Valid.MtimeNow() {
		return n.SetTime(ctx, time.Now())
	} else if req.Valid.Mtime() {
		return n.SetTime(ctx, req.Mtime)
	}
	return nil
}

// Check interface satisfied
var _ fusefs.NodeRequestLookuper = (*Dir)(nil)

// Lookup looks up a specific entry in the receiver.
//
// Lookup should return a Node corresponding to the entry.  If the
// name does not exist in the directory, Lookup should return ENOENT.
//
// Lookup need not to handle the names "." and "..".
func (d *Dir) Lookup(ctx context.Context, req *fuse.LookupRequest, resp *fuse.LookupResponse) (fusefs.Node, error) {
	n, err := d.n.Lookup(ctx, req.Name)
	if err != nil {
		return nil, translateError(err)
	}
	resp.EntryValid = attrValid
	return d.fsys.node(n), nil
}

// Check interface satisfied
var _ fusefs.HandleReadDirAller = (*Dir)(nil)

// ReadDirAll reads the contents of the directory
func (d *Dir) ReadDirAll(ctx context.Context) ([]fuse.Dirent, error) {
	items, err := d.n.List(ctx)
	if err != nil {
		return nil, translateError(err)
	}
	dirents := make([]fuse.Dirent, 0, len(items)+2)
	dirents = append(dirents, fuse.Dirent{Type: fuse.DT_Dir, Name: "."}, fuse.Dirent{Type: fuse.DT_Dir, Name: ".."})
	for _, item := range items {
		if len(item.Name) > 255 { // Linux can't have it
			continue
		}
		e := fuse.Dirent{Type: fuse.DT_File, Name: item.Name}
		if item.Dir {
			e.Type = fuse.DT_Dir
		}
		dirents = append(dirents, e)
	}
	return dirents, nil
}

var _ fusefs.NodeCreater = (*Dir)(nil)

// Create makes a new file
func (d *Dir) Create(ctx context.Context, req *fuse.CreateRequest, resp *fuse.CreateResponse) (fusefs.Node, fusefs.Handle, error) {
	m := mode(req.Flags)
	m.New = req.Flags&fuse.OpenExclusive != 0
	h, err := d.n.Create(by(ctx, &req.Header), req.Name, m)
	if err != nil {
		return nil, nil, translateError(err)
	}
	resp.EntryValid = attrValid
	return d.fsys.node(h.Node()), &FileHandle{h}, nil
}

var _ fusefs.NodeMkdirer = (*Dir)(nil)

// Mkdir creates a new directory
func (d *Dir) Mkdir(ctx context.Context, req *fuse.MkdirRequest) (fusefs.Node, error) {
	n, err := d.n.Mkdir(ctx, req.Name)
	if err != nil {
		return nil, translateError(err)
	}
	return d.fsys.node(n), nil
}

var _ fusefs.NodeRemover = (*Dir)(nil)

// Remove removes the entry with the given name from
// the receiver, which must be a directory.  The entry to be removed
// may correspond to a file (unlink) or to a directory (rmdir).
func (d *Dir) Remove(ctx context.Context, req *fuse.RemoveRequest) error {
	return translateError(d.n.Remove(ctx, req.Name))
}

// Check interface satisfied
var _ fusefs.NodeRenamer = (*Dir)(nil)

// Rename the file
func (d *Dir) Rename(ctx context.Context, req *fuse.RenameRequest, newDir fusefs.Node) error {
	destDir, ok := newDir.(*Dir)
	if !ok {
		return syscall.EINVAL
	}
	if err := d.n.Rename(by(ctx, &req.Header), req.OldName, destDir.n, req.NewName, true); err != nil {
		return translateError(err)
	}

	// Invalidate the new directory entry so it gets re-read (in
	// the background otherwise we cause a deadlock)
	//
	// See https://github.com/rclone/rclone/issues/4977 for why
	go func() { _ = d.fsys.server.InvalidateEntry(newDir, req.NewName) }()
	return nil
}

// Check interface satisfied
var _ fusefs.NodeFsyncer = (*Dir)(nil)

// Fsync the directory. All changes of folders are on the device already.
func (d *Dir) Fsync(context.Context, *fuse.FsyncRequest) error { return nil }
