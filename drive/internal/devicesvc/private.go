package devicesvc

import (
	"fmt"
	"os"
)

// PrivateDir makes a new folder that only root (Windows: SYSTEM and the administrators) can read and change.
func (s System) PrivateDir() (string, error) {
	if s.GOOS == "windows" && s.Root == "" {
		return newAdminDir("procy-service-", "")
	}
	parent := ""
	if s.Root == "" && s.IsAdmin != nil && s.IsAdmin() {
		parent = "/tmp" // not TMPDIR: in a folder of a person, that person could swap ours
	}
	return os.MkdirTemp(parent, "procy-service-")
}

// CheckPrivateDir refuses a folder that isn't one of PrivateDir.
func (s System) CheckPrivateDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s isn't a folder", dir)
	}
	if s.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s isn't root's alone", dir)
	}
	if s.GOOS == "windows" && s.Root != "" {
		return nil
	}
	return s.onlyAdmins(dir, st)
}
