package vfs

import (
	"context"
	"errors"
	"syscall"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

var codes = map[string]syscall.Errno{
	remote.CodeNotFound: syscall.ENOENT, remote.CodeExists: syscall.EEXIST, remote.CodeDenied: syscall.EACCES,
	remote.CodeReadOnly: syscall.EROFS, remote.CodeNotEmpty: syscall.ENOTEMPTY, remote.CodeIsDir: syscall.EISDIR,
	remote.CodeNotDir: syscall.ENOTDIR, remote.CodeInUse: syscall.EBUSY, remote.CodeNoSpace: syscall.ENOSPC,
	remote.CodeBadName: syscall.EINVAL, remote.CodeBadRequest: syscall.EINVAL, remote.CodeUnsupported: syscall.ENOTSUP,
	remote.CodeChanged: syscall.EBUSY,
}

// Errno returns what a program gets for an error.
func Errno(err error) syscall.Errno {
	var e syscall.Errno
	switch {
	case err == nil:
		return 0
	case remote.Code(err) != "":
		if e, ok := codes[remote.Code(err)]; ok {
			return e
		}
		return syscall.EIO
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	case offline(err):
		return syscall.ETIMEDOUT
	case errors.Is(err, cache.ErrGone):
		return syscall.ESTALE
	case errors.As(err, &e):
		return e
	}
	return syscall.EIO
}

func offline(err error) bool {
	return errors.Is(err, remote.ErrOffline) || errors.Is(err, remote.ErrLost) || errors.Is(err, remote.ErrTimeout)
}

func notFound(err error) bool { return remote.Code(err) == remote.CodeNotFound }
