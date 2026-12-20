package devicesvc

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ProcyJSON is the device's procy.json, written by the pairing installer and the update script. It has no
// credential.
type ProcyJSON struct {
	V           int    `json:"v"`
	PairingURL  string `json:"pairing_url"`  // GET <pairing_url>/update is the update script
	ProcyBin    string `json:"procy_bin"`    // where the installer or updater put procy; "" when it left another program
	ProcySHA256 string `json:"procy_sha256"` // of the file it put there
	WrittenBy   string `json:"written_by"`   // install | update | msi | package
}

// ReadProcyJSON is Host.ReadProcyJSON.
func ReadProcyJSON(path string, asRoot bool) (ProcyJSON, error) {
	return Host.ReadProcyJSON(path, asRoot)
}

// ReadProcyJSON reads procy.json. asRoot: refuse a file that someone other than root (Windows: SYSTEM,
// Administrators, TrustedInstaller) owns or can write, because root acts on what it says.
func (s System) ReadProcyJSON(path string, asRoot bool) (ProcyJSON, error) {
	var pj ProcyJSON
	if asRoot {
		if err := s.trusted(path); err != nil {
			return pj, err
		}
	}
	b, err := s.ReadFile(path)
	if err != nil {
		return pj, err
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		return pj, fmt.Errorf("%s can't be read: %w", path, err)
	}
	if pj.PairingURL != "" {
		if err := CheckURL(pj.PairingURL); err != nil {
			return ProcyJSON{}, fmt.Errorf("%s: pairing_url %w", path, err)
		}
	}
	return pj, nil
}

// CheckURL refuses an address that isn't http(s), or has a user, a query or a fragment.
func CheckURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("isn't an address such as https://procy.example.com/pairing")
	}
	return nil
}

// trusted refuses a file that isn't root's alone.
func (s System) trusted(path string) error {
	st, err := os.Lstat(s.Path(path))
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file; not used", path)
	}
	return s.onlyAdmins(path, st)
}

// onlyAdmins refuses a file or folder that others than root (Windows: the administrators) own or can change.
func (s System) onlyAdmins(path string, st fs.FileInfo) error {
	if s.GOOS == "windows" {
		if s.Root == "" {
			return windowsACLTrusted(path)
		}
		return nil
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s can be changed by others than root (mode %04o); not used", path, st.Mode().Perm())
	}
	if uid := s.owner(path, st); uid != 0 {
		return fmt.Errorf("%s isn't owned by root (owner %d); not used", path, uid)
	}
	return nil
}

// CheckProgram refuses a program that others than root (Windows: the administrators) can change, itself or through
// its folder, before it becomes the program of a service.
func (s System) CheckProgram(path string) error {
	if err := s.trusted(path); err != nil {
		return err
	}
	if s.GOOS != "windows" {
		return nil
	}
	dir := path[:strings.LastIndexAny(path, `\/`)]
	st, err := os.Lstat(s.Path(dir))
	if err != nil {
		return err
	}
	return s.onlyAdmins(dir, st)
}

// RootOwned refuses a file unless it and every folder above it are root's, and nobody else can change them.
// path is absolute and without links.
func (s System) RootOwned(path string) error {
	if err := s.trusted(path); err != nil {
		return err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		st, err := os.Lstat(s.Path(dir))
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("%s isn't a folder; not used", dir)
		}
		if err := s.onlyAdmins(dir, st); err != nil {
			return err
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

func (s System) owner(path string, st fs.FileInfo) int {
	if s.Owner != nil {
		return s.Owner(path)
	}
	return fileOwner(st)
}
