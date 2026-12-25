//go:build linux || windows

package drive

import (
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// Settings are how a drive keeps files on this computer. procy mount uses MountSettings; a cloud drive has its own.
type Settings struct {
	MaxSize   int64         // of files that are only kept to be read again
	MinFree   int64         // on the disk, for which those are given up
	MaxAge    time.Duration // how long files stay that nobody uses
	SaveAfter time.Duration // how long a file has to be closed and unchanged before it is saved
	Fresh     time.Duration // how long a folder is believed to be as it was listed; 0 is the vfs's default
	ReadOnly  bool
}

// Keeping files on this computer.
const (
	cacheMax     = 10 << 30
	cacheFree    = 1 << 30
	cacheReserve = 128 << 20
	cacheAge     = 7 * 24 * time.Hour
)

// MountSettings are those of procy mount.
func MountSettings() Settings {
	return Settings{MaxSize: cacheMax, MinFree: cacheFree, MaxAge: cacheAge, SaveAfter: time.Second}
}

// Options returns the options of a vfs with these settings. The rest of the options are base's.
func (s Settings) Options(base vfs.Options) vfs.Options {
	o := base
	o.Cache.MaxSize, o.Cache.MinFree, o.Cache.MaxAge, o.Cache.SaveAfter = s.MaxSize, s.MinFree, s.MaxAge, s.SaveAfter
	if o.Cache.Reserve == 0 {
		o.Cache.Reserve = cacheReserve
	}
	o.Fresh = s.Fresh
	o.ReadOnly = o.ReadOnly || s.ReadOnly
	return o
}

// Apply changes what can change while the vfs is used: all but ReadOnly.
func (s Settings) Apply(v *vfs.VFS) {
	v.Cache().SetLimits(cache.Limits{SaveAfter: s.SaveAfter, MaxAge: s.MaxAge, MaxSize: s.MaxSize, MinFree: s.MinFree})
	v.SetFresh(s.Fresh)
}

// MountOptions are for MountAt.
type MountOptions struct {
	Name     string // what the system shows as the source or share
	ReadOnly bool
	// AllUsers: all accounts of the computer may use the drive. On Windows a drive of Local System is always for all.
	AllUsers bool
}

// FoldLookup tells whether the file system of this system finds names in another case (Windows).
const FoldLookup = foldLookup

// VolumeName makes a name that the system can show for a drive, from any text.
func VolumeName(s string) string { return cleanName(s) }

// ForceUnmount unmounts a drive whose program can't any more (Linux; WinFsp does it when the program ends).
func ForceUnmount(path string) { forceUnmount(path) }
