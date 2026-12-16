package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/rclone/osfile"
	"github.com/pohcee/procy-cli/drive/internal/rclone/ranges"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Version tells one state of a file on the device from another.
type Version struct {
	Size  int64 `json:"size"`
	MTime int64 `json:"mtime"`
}

// VersionOf returns the version of an entry, and nil for nil.
func VersionOf(e *remote.Entry) *Version {
	if e == nil {
		return nil
	}
	return &Version{Size: e.Size, MTime: e.MTime}
}

// expect returns what a save expects to find. Nil is no file.
func (v *Version) expect() *remote.Expect {
	if v == nil {
		return &remote.Expect{Absent: true}
	}
	return &remote.Expect{Size: v.Size, MTime: v.MTime}
}

// Is tells whether an entry is this version.
func (v *Version) Is(e *remote.Entry) bool { return v.is(e) }

func (v *Version) is(e *remote.Entry) bool {
	if v == nil || e == nil {
		return v == nil && e == nil
	}
	return v.Size == e.Size && v.MTime == e.MTime
}

// sameTime tells whether a storage made got of the time that was sent. Many only keep seconds, FAT every second one.
func sameTime(sent, got int64) bool {
	if sent == got {
		return true
	}
	for _, step := range []time.Duration{100, time.Microsecond, time.Millisecond, time.Second, 2 * time.Second} {
		if sent-sent%int64(step) == got {
			return true
		}
	}
	return false
}

// sent is a save that got no answer. Contents tells which of our changes it had.
type sent struct {
	Version
	Contents int64 `json:"contents"`
}

// leftover is a file that was perhaps saved under a name that it no longer has.
type leftover struct {
	Name string `json:"name"`
	Sent []sent `json:"sent"`
}

// info is what is kept about a cached file beside its contents.
type info struct {
	Name    string        `json:"name"` // the path on the device
	Size    int64         `json:"size"`
	ModTime int64         `json:"mod_time"`
	Used    time.Time     `json:"used"`
	Seq     int64         `json:"seq"`            // of two with one name the higher one is right
	Parts   ranges.Ranges `json:"parts"`          // what is here; a changed file is always here in full
	From    *Version      `json:"from,omitempty"` // the version on the device that the contents are from

	// For a file with changes that the device doesn't have yet:
	Dirty bool `json:"dirty,omitempty"`
	// Open: a program is still writing. If this is found after a crash, the file may be half done.
	Open bool `json:"open,omitempty"`
	// Base is what has to be on the device when the file is saved. Nil: nothing.
	Base *Version `json:"base,omitempty"`
	// Sent are the saves that got no answer. One of them may be what is on the device now.
	Sent []sent `json:"sent,omitempty"`
	// Contents gets another number with each change.
	Contents int64 `json:"contents,omitempty"`
	// SaveAs is the name of the conflict copy that this is saved as.
	SaveAs string `json:"save_as,omitempty"`
	// NewCopy: nobody was told of that copy yet.
	NewCopy bool `json:"new_copy,omitempty"`
	// Recovered: found with Open after a crash. It never replaces what is on the device.
	Recovered bool       `json:"recovered,omitempty"`
	Leftover  []leftover `json:"leftover,omitempty"`
}

// target is the name under which the file is saved.
func (i *info) target() string {
	if i.SaveAs != "" {
		return i.SaveAs
	}
	return i.Name
}

const (
	dataSuffix = ".data"
	infoSuffix = ".json"
)

// files names the files of an item. They are numbered: the names on the device may be too long for this computer, differ
// only in case, or be ones it can't have. So a rename never has to move a file that is open.
func (c *Cache) files(id string) (data, meta string) {
	return filepath.Join(c.dir, id+dataSuffix), filepath.Join(c.dir, id+infoSuffix)
}

// write saves the info so that there is always a whole one, also after a power cut if sync is set.
func (i *info) write(path string, sync bool) error {
	b, err := json.Marshal(i)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: our own folder
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil && sync {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = patiently(func() error { return os.Rename(tmp, path) })
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("the notes about a file can't be written: %w", err)
	}
	return nil
}

func readInfo(path string) (*info, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: our own folder
	if err != nil {
		return nil, err
	}
	i := &info{}
	if err := json.Unmarshal(b, i); err != nil {
		return nil, err
	}
	if i.Name == "" || i.Size < 0 {
		return nil, errors.New("the notes about a file make no sense")
	}
	return i, nil
}

// patiently tries something again for a moment: on Windows a virus scanner may have the file open.
func patiently(do func() error) error {
	err := do()
	if runtime.GOOS != "windows" {
		return err
	}
	for wait := 5 * time.Millisecond; err != nil && !os.IsNotExist(err) && wait < time.Second; wait *= 2 {
		time.Sleep(wait)
		err = do()
	}
	return err
}

func openData(path string) (*os.File, error) {
	return osfile.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

func (i *info) whole() bool {
	return i.Size == 0 || i.Parts.Present(ranges.Range{Pos: 0, Size: i.Size})
}

func (i *info) setWhole() {
	i.Parts = nil
	if i.Size > 0 {
		i.Parts = ranges.Ranges{{Pos: 0, Size: i.Size}}
	}
}

func (i *info) clone() *info {
	c := *i
	c.Parts = slices.Clone(i.Parts)
	c.Sent = slices.Clone(i.Sent)
	c.Leftover = slices.Clone(i.Leftover)
	return &c
}
