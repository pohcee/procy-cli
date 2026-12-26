//go:build linux

package fuse

import (
	"context"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"bazil.org/fuse"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// What Linux asks with an open file is about that one, not about the file that has its name now.
func TestOpenFileWasReplaced(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("a.txt", "old contents")
	r := remote.New(remote.Options{
		URL: s.Socket(), Target: remote.Target{Kind: remote.KindSFTP, ClientID: "c1"},
		Header: func(context.Context) (http.Header, error) { return nil, nil },
	}.Quick())
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { r.Run(ctx); close(over) }()
	t.Cleanup(func() { cancel(); <-over })
	v, err := vfs.New(r, vfs.Options{Cache: cache.Options{Dir: t.TempDir(), SaveAfter: 10 * time.Millisecond}})
	require.NoError(t, err)
	t.Cleanup(v.Close)
	f := newFS(v, false)
	node, err := f.Root()
	require.NoError(t, err)
	root := node.(*Dir)
	me := fuse.Header{Pid: uint32(os.Getpid())} //nolint:gosec // G115: a number of a process

	found, err := root.Lookup(ctx, &fuse.LookupRequest{Header: me, Name: "a.txt"}, &fuse.LookupResponse{})
	require.NoError(t, err)
	old := found.(*File)
	h, err := old.Open(ctx, &fuse.OpenRequest{Header: me, Flags: fuse.OpenReadWrite}, &fuse.OpenResponse{})
	require.NoError(t, err)
	defer func() { _ = h.(*FileHandle).Release(ctx, nil) }()
	read := &fuse.ReadResponse{Data: make([]byte, 100)}
	require.NoError(t, h.(*FileHandle).Read(ctx, &fuse.ReadRequest{Header: me, Size: 100}, read)) // what wasn't read is gone with the file
	require.Equal(t, "old contents", string(read.Data))
	_, n, err := root.Create(ctx, &fuse.CreateRequest{Header: me, Name: "new", Flags: fuse.OpenWriteOnly | fuse.OpenCreate}, &fuse.CreateResponse{})
	require.NoError(t, err)
	require.NoError(t, n.(*FileHandle).Write(ctx, &fuse.WriteRequest{Header: me, Data: []byte("new contents!")}, &fuse.WriteResponse{}))
	require.NoError(t, n.(*FileHandle).Release(ctx, nil))
	require.NoError(t, v.Root().Rename(ctx, "new", v.Root(), "a.txt", true))

	resp := &fuse.SetattrResponse{}
	require.NoError(t, old.Setattr(ctx, &fuse.SetattrRequest{Header: me, Valid: fuse.SetattrSize | fuse.SetattrHandle, Size: 3}, resp))
	require.Equal(t, uint64(3), resp.Attr.Size)
	now, err := v.Lookup(ctx, "a.txt")
	require.NoError(t, err)
	require.Equal(t, int64(13), now.Attr().Size)
}

// The kernel is told that files can't be polled, so it stops asking: Go's runtime polls the files it opens.
func TestNoPoll(t *testing.T) {
	require.ErrorIs(t, (&FileHandle{}).Poll(t.Context(), &fuse.PollRequest{}, &fuse.PollResponse{}), syscall.ENOSYS)
	require.ErrorIs(t, (&File{}).Poll(t.Context(), &fuse.PollRequest{}, &fuse.PollResponse{}), syscall.ENOSYS)
}
