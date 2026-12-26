//go:build linux || windows

// Package drive runs a mounted drive: a program in the background for each one, and the way in which the commands talk to
// it.
package drive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/address"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/secret"
)

// Spec is all that is needed to mount a drive, without secrets. It is kept beside the cache.
type Spec struct {
	Auth     auth.Auth     `json:"auth"`
	User     string        `json:"user"` // at the Procy server
	Source   string        `json:"source"`
	DeviceID string        `json:"device_id"`
	As       string        `json:"as,omitempty"`
	Target   remote.Target `json:"target"`
	Mount    string        `json:"mount"`
	// Made: the folder wasn't there before, so it goes when the drive does.
	Made    bool `json:"made,omitempty"`
	AtLogin bool `json:"at_login,omitempty"`
	// CacheMax is the most that files which are only kept to be read again may take on this computer; 0 is the
	// default. Only shared storage has it.
	CacheMax int64 `json:"cache_max,omitempty"`
}

// KindShared is the Target.Kind of the organization's shared storage (procy mount shared): a bucket that the server
// gives access to, not a folder of a device.
const KindShared = "shared"

// SourceShared is what a person types for shared storage, and its Source.
const SourceShared = "shared"

// Shared tells whether the drive is the organization's shared storage.
func (s *Spec) Shared() bool { return s.Target.Kind == KindShared }

// store is where the drive's files are saved, in words.
func (s *Spec) store() string {
	if s.Shared() {
		return "in shared storage"
	}
	return "on the device"
}

// SetShared makes the spec one of shared storage.
func (s *Spec) SetShared() {
	s.Source, s.DeviceID = SourceShared, ""
	s.Target.Kind, s.Target.Host, s.Target.Port, s.Target.Share, s.Target.Path = KindShared, "", 0, "", ""
}

// Key tells drives apart. Who signs in to the device isn't known before, so see openCache for that.
func (s *Spec) Key() string {
	b, _ := json.Marshal([]string{s.folder(), strings.ToLower(s.As)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

// folder is what is mounted, without the account.
func (s *Spec) folder() string {
	t := s.Target
	b, _ := json.Marshal([]any{
		strings.ToLower(s.Auth.Host), s.User, s.Auth.Org, s.DeviceID, t.Kind, strings.ToLower(t.Host), t.Port, strings.ToLower(t.Share), t.Path,
	})
	return string(b)
}

// SetSource fills the target in from what a person typed.
func (s *Spec) SetSource(src *address.Source) {
	s.Source = src.String()
	s.Target.Kind, s.Target.Host, s.Target.Port, s.Target.Share, s.Target.Path = src.Kind, src.Host, src.Port, src.Share, src.Path
}

var notInNames = regexp.MustCompile(`[<>:"/\\|?*,;=\x00-\x1f]+`)

func cleanName(source string) string {
	name := strings.Trim(notInNames.ReplaceAllString(source, "-"), " .-")
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60])
	}
	return name
}

// shareName is what Windows shows a drive as. It takes two drives with one name for the same.
func shareName(s *Spec, others []*Spec) string {
	name := cleanName(s.Source)
	for _, o := range others {
		if o.Key() != s.Key() && strings.EqualFold(cleanName(o.Source), name) {
			return name + "-" + s.Key()[:6]
		}
	}
	return name
}

// Base is the folder of all drives.
func Base() (string, error) {
	if dir := os.Getenv("PROCY_DRIVES_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	return dataDir()
}

// Dir returns the folder of a drive.
func Dir(key string) (string, error) {
	base, err := Base()
	if err != nil {
		return "", err
	}
	if len(key) != 12 || strings.Trim(key, "0123456789abcdef") != "" {
		return "", errors.New("there is no such drive")
	}
	return filepath.Join(base, key), nil
}

// Save keeps the spec beside the cache.
func (s *Spec) Save() error {
	dir, err := Dir(s.Key())
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return secret.WritePlain(filepath.Join(dir, "drive.json"), b)
}

// Load returns the spec of a drive.
func Load(key string) (*Spec, error) {
	dir, err := Dir(key)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "drive.json")) //nolint:gosec // G304: checked by Dir
	if err != nil {
		return nil, err
	}
	s := &Spec{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("the notes about a drive can't be read: %w", err)
	}
	if s.Key() != key {
		return nil, errors.New("the notes about a drive are of another one")
	}
	return s, nil
}

// Known is a drive that is mounted, or has something left here.
type Known struct {
	Key     string  `json:"-"`
	Spec    *Spec   `json:"-"`
	Running bool    `json:"running"`
	Status  *Status `json:"status,omitempty"` // of one that runs and answers
	Left    int     `json:"unsaved_files"`
	// Others are files that were changed as another account, and wait for it.
	Others  []AccountLeft  `json:"other_accounts,omitempty"`
	Notices []cache.Notice `json:"notices,omitempty"`
}

// AccountLeft is how many files that were changed as an account aren't saved.
type AccountLeft struct {
	Account string `json:"account"`
	Files   int    `json:"unsaved_files"`
}

// All returns the drives, sorted by where they are mounted.
func All() ([]Known, error) {
	base, err := Base()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Known
	for _, e := range entries {
		spec, err := Load(e.Name())
		if err != nil {
			continue
		}
		all = append(all, look(e.Name(), spec))
	}
	slices.SortFunc(all, func(a, b Known) int { return strings.Compare(a.Spec.Mount, b.Spec.Mount) })
	return all, nil
}

func look(key string, spec *Spec) Known {
	k := Known{Key: key, Spec: spec}
	dir, _ := Dir(key)
	k.Notices = readNotices(dir)
	k.Running = running(dir)
	if k.Running {
		if st, err := Ask(key); err == nil {
			k.Status = st
			k.Left, k.Others = st.UnsavedFiles, st.Others
			return k
		}
	}
	if k.Others, k.Left = leftIn(dir, ""); len(caches(dir)) < 2 {
		k.Others = nil // nobody has to choose
	}
	return k
}

// EndedLately tells whether a drive of shared storage that doesn't run ended in the last day (an administrator ended
// it, or moved shared storage), as its last notice says. Nobody may have seen the notice when it came.
func EndedLately(k *Known) bool {
	if k.Running || len(k.Notices) == 0 {
		return false
	}
	n := k.Notices[len(k.Notices)-1]
	return n.Kind == noticeEnded && time.Since(n.At) < 24*time.Hour
}

// Running tells whether the program of a drive runs.
func Running(key string) bool {
	dir, err := Dir(key)
	return err == nil && running(dir)
}

func running(dir string) bool {
	unlock, err := secret.Lock(filepath.Join(dir, "lock"), false)
	if unlock != nil {
		unlock()
		return false
	}
	return err == nil
}

// Forget deletes all that is kept of a drive that isn't mounted. It refuses while files in it aren't saved.
func Forget(key string) error {
	dir, err := Dir(key)
	if err != nil {
		return err
	}
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	if unlock == nil {
		return errors.New("the drive is still mounted")
	}
	if err := forget(dir); err != nil {
		unlock()
		return err
	}
	unlock()
	for range 25 { // who asks whether it runs makes the lock again
		if err = os.RemoveAll(dir); err == nil {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	return err
}

func forget(dir string) error {
	if _, n := leftIn(dir, ""); n > 0 {
		return fmt.Errorf("the drive has %s not saved on the device yet. Map it again to save what is there, or delete %s yourself", files(n), dir)
	}
	for _, path := range caches(dir) {
		lost := filepath.Join(path, "lost")
		if all, _ := os.ReadDir(lost); len(all) > 0 {
			return fmt.Errorf("after a crash, files were put in %s that may have changes which aren't on the device. Keep what you need of them, delete that folder, and try again", lost)
		}
	}
	// What says whose files these are goes last: else nobody could find out why something is left.
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "drive.json" && e.Name() != "lock" {
			err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	if err != nil {
		return fmt.Errorf("not all that is kept for the drive can be deleted: %w", err)
	}
	return nil
}

const maxNotices = 50

func readNotices(dir string) (all []cache.Notice) {
	b, err := os.ReadFile(filepath.Join(dir, "notices.json")) //nolint:gosec // G304: our own folder
	if err == nil {
		_ = json.Unmarshal(b, &all)
	}
	return all
}

func addNotice(dir string, n cache.Notice) {
	all := append(readNotices(dir), n)
	if len(all) > maxNotices {
		all = all[len(all)-maxNotices:]
	}
	if b, err := json.Marshal(all); err == nil {
		_ = secret.WritePlain(filepath.Join(dir, "notices.json"), b)
	}
}

// Explain says a notice in words.
func Explain(n cache.Notice) string { return remote.Plain(explain(n)) } // the names are anybody's

func explain(n cache.Notice) string {
	switch n.Kind {
	case noticeStart:
		return fmt.Sprintf("The drive %s can't be mapped: %s", n.Path, sentence(n.Err))
	case noticeEnded:
		return fmt.Sprintf("The drive %s was unmapped. %s", n.Path, n.Err)
	case noticeKept:
		return fmt.Sprintf("%s couldn't be saved on the device before the drive ended. Nothing is lost: what isn't saved stays on this computer until the drive is mapped again.", n.Path)
	case cache.NoticeConflict:
		return fmt.Sprintf("%s was changed by somebody else too. Your version is in %s.", n.Path, n.Copy)
	case cache.NoticeOther:
		return fmt.Sprintf("%s was changed by somebody else before you saved it. Their version is in %s.", n.Path, n.Copy)
	case cache.NoticeRecovered:
		if n.Copy == "" {
			return fmt.Sprintf("%s may be incomplete: it was still being written when this computer stopped.", n.Path)
		}
		return fmt.Sprintf("%s wasn't written to its end when this computer stopped. What was written is in %s.", n.Path, n.Copy)
	case cache.NoticeFailed:
		return fmt.Sprintf("%s can't be saved: %s It is kept on this computer and tried again.", n.Path, sentence(n.Err))
	case cache.NoticeFolder:
		return fmt.Sprintf("The folder %s can't be shown: %s", "/"+n.Path, sentence(n.Err))
	case cache.NoticeLost:
		return fmt.Sprintf("A file that wasn't saved is damaged. What is left of it is in %s.", n.Copy)
	}
	return n.Path + ": " + n.Kind
}

func sentence(s string) string {
	if s != "" && !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}
