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

// Expected returns this version as what a request expects to find.
func (v *Version) Expected() *remote.Expect { return v.expect() }

// Is tells whether an entry is this version.
func (v *Version) Is(e *remote.Entry) bool { return v.is(e) }

func (v *Version) is(e *remote.Entry) bool {
	if v == nil || e == nil {
		return v == nil && e == nil
	}
	return v.Size == e.Size && v.MTime == e.MTime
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
	// Contents gets another number with each change. No other file has the same, as Sent may be of one that this replaced.
	Contents int64 `json:"contents,omitempty"`
	// SaveAs is the name of the conflict copy that this is saved as.
	SaveAs string `json:"save_as,omitempty"`
	// NewCopy: nobody was told of that copy yet.
	NewCopy bool `json:"new_copy,omitempty"`
	// Recovered: found with Open after a crash. It never replaces what is on the device.
	Recovered bool `json:"recovered,omitempty"`
	// Half: so it was, but it is saved under its own name, as the device had nothing there.
	Half     bool       `json:"half,omitempty"`
	Leftover []leftover `json:"leftover,omitempty"`
	// Over is the version that the programs which changed the file have seen. Nil: there was none.
	Over *Version `json:"over,omitempty"`
	// Missed: they have seen an older one only, so the file can't replace what is on the device.
	Missed bool `json:"missed,omitempty"`
	// By is the program that changed the file last.
	By string `json:"by,omitempty"`
	// Others are programs that changed it before that, since it was last saved.
	Others []string `json:"others,omitempty"`
	// After are files that programs deleted, and that the device keeps until this one is saved: else it would have nothing
	// for a while when a program first moves the old file away, and then writes the new one.
	After []after `json:"after,omitempty"`
}

type after struct {
	Name string `json:"name"`
	Version
}

// target is the name under which the file is saved.
func (i *info) target() string {
	if i.SaveAs != "" {
		return i.SaveAs
	}
	return i.Name
}

// recover is for a file of which nobody can tell after a crash whether it is whole, or still wanted. It goes beside what
// the device has, also if that is a conflict copy, and nothing is deleted for it.
func (i *info) recover() {
	i.Recovered, i.NewCopy, i.After = true, false, nil
	if i.SaveAs != "" {
		i.SaveAs, i.Base, i.Sent = "", nil, nil
	}
}

const (
	dataSuffix = ".data"
	infoSuffix = ".json"
	// cleanSuffix marks contents that the device has too. The mark is made before the first of them are written, and goes
	// before a program changes any. So what has none after a crash may be somebody's work, whatever the notes say.
	cleanSuffix = ".clean"
)

// files names the files of an item. They are numbered: the names on the device may be too long for this computer, differ
// only in case, or be ones it can't have. So a rename never has to move a file that is open.
func (c *Cache) files(id string) (data, meta string) {
	return filepath.Join(c.dir, id+dataSuffix), filepath.Join(c.dir, id+infoSuffix)
}

// write saves the info so that there is always a whole one. With sync, and after a syncDir, also after a power cut.
func (i *info) write(path string, sync bool) error {
	flush := func(*os.File) error { return nil }
	if sync {
		flush = (*os.File).Sync
	}
	tmp := path + ".new"
	err := i.writeTo(tmp, flush)
	if err == nil {
		if err = patiently(func() error { return replaceFile(tmp, path, sync) }); err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err != nil {
		return fmt.Errorf("the notes about a file can't be written: %w", err)
	}
	return nil
}

// writeTo leaves no file if it fails.
func (i *info) writeTo(path string, flush func(*os.File) error) error {
	b, err := json.Marshal(i)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: our own folder
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = flush(f)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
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
	c.After = slices.Clone(i.After)
	c.Others = slices.Clone(i.Others)
	return &c
}

func (i *info) changedBy(by string) {
	if i.By != by && !slices.Contains(i.Others, i.By) {
		i.Others = append(i.Others, i.By)
	}
	i.By = by
}

// programs returns all whose changes the device doesn't have yet.
func (i *info) programs() []string { return append(slices.Clone(i.Others), i.By) }
