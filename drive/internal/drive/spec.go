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
	"slices"
	"strings"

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
}

// Key tells drives apart. What differs only in it has one cache, so it has all that says whose files these are.
func (s *Spec) Key() string {
	t := s.Target
	b, _ := json.Marshal([]any{
		strings.ToLower(s.Auth.Host), s.User, s.Auth.Org, s.DeviceID, t.Kind, strings.ToLower(t.Host), t.Port,
		strings.ToLower(t.Share), t.Path, strings.ToLower(s.As),
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

// SetSource fills the target in from what a person typed.
func (s *Spec) SetSource(src *address.Source) {
	s.Source = src.String()
	s.Target.Kind, s.Target.Host, s.Target.Port, s.Target.Share, s.Target.Path = src.Kind, src.Host, src.Port, src.Share, src.Path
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
	Key     string         `json:"-"`
	Spec    *Spec          `json:"-"`
	Running bool           `json:"running"`
	Status  *Status        `json:"status,omitempty"` // of one that runs and answers
	Left    int            `json:"unsaved_files"`
	Notices []cache.Notice `json:"notices,omitempty"`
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
			k.Left = st.UnsavedFiles
			return k
		}
	}
	k.Left = cache.Left(filepath.Join(dir, "cache"))
	return k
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
	unlock, err := secret.Lock(filepath.Join(dir, "lock"), false)
	if err != nil {
		return err
	}
	if unlock == nil {
		return errors.New("the drive is still mounted")
	}
	n := cache.Left(filepath.Join(dir, "cache"))
	lost, _ := os.ReadDir(filepath.Join(dir, "cache", "lost"))
	if n += len(lost); n > 0 {
		unlock()
		return fmt.Errorf("%d files of this drive aren't saved on the device yet. Mount it again to save them, or delete %s yourself", n, dir)
	}
	_ = os.RemoveAll(filepath.Join(dir, "cache"))
	unlock()
	return os.RemoveAll(dir)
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
func Explain(n cache.Notice) string {
	switch n.Kind {
	case cache.NoticeConflict:
		return fmt.Sprintf("%s was changed by somebody else too. Your version is in %s.", n.Path, n.Copy)
	case cache.NoticeOther:
		return fmt.Sprintf("%s was changed by somebody else before you saved it. Their version is in %s.", n.Path, n.Copy)
	case cache.NoticeRecovered:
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
