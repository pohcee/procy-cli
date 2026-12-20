package devicesvc

import (
	"crypto/rand"
	"fmt"
	"path/filepath"
	"regexp"
	"unsafe"

	"golang.org/x/sys/windows"
)

var sidText = regexp.MustCompile(`^S-1(-[0-9]{1,10}){1,15}$`)

// adminDirACL is for a folder that SYSTEM and the administrators own and change, and nobody else: not inherited (P),
// and OW (the owner's rights) ends the right of an owner to change it, for what a person who is an administrator makes
// in it. reader, a SID, may read.
func adminDirACL(reader string) (string, error) {
	acl := "O:BAG:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FR;;;OW)"
	if reader != "" {
		if !sidText.MatchString(reader) {
			return "", fmt.Errorf("%q isn't a SID", reader)
		}
		acl += "(A;OICI;FRFX;;;" + reader + ")"
	}
	return acl, nil
}

func newAdminDir(prefix, reader string) (string, error) {
	return AdminDir(prefix+rand.Text(), reader)
}

// AdminDirPath is where AdminDir makes a folder.
func AdminDirPath(name string) (string, error) {
	win, err := windows.GetSystemWindowsDirectory() // not from the environment, which is a person's
	if err != nil {
		return "", err
	}
	return filepath.Join(win, "Temp", name), nil
}

// AdminDir makes the folder name in Windows' folder for temporary files, with its rights from the start. It is an error
// if there is one already.
func AdminDir(name, reader string) (string, error) {
	path, err := AdminDirPath(name)
	if err != nil {
		return "", err
	}
	acl, err := adminDirACL(reader)
	if err != nil {
		return "", err
	}
	sd, err := windows.SecurityDescriptorFromString(acl)
	if err != nil {
		return "", err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	if err := windows.CreateDirectory(p, &sa); err != nil {
		return "", fmt.Errorf("making %s: %w", path, err)
	}
	return path, nil
}

// SystemProgram is the path of a program of Windows: never from the PATH.
func SystemProgram(name string) string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return name
	}
	if name == "powershell" {
		return filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe")
	}
	return filepath.Join(dir, name+".exe")
}

// scriptEnv has PowerShell take modules only from folders of the administrators, not from the person's documents.
func scriptEnv() []string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil
	}
	path := filepath.Join(dir, "WindowsPowerShell", "v1.0", "Modules")
	if programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0); err == nil {
		path += ";" + filepath.Join(programs, "WindowsPowerShell", "Modules")
	}
	return []string{"PSModulePath=" + path}
}

// RemoveAtRestart has Windows delete files and empty folders at its next start, for what is still in use now.
func RemoveAtRestart(paths ...string) {
	for _, path := range paths {
		if p, err := windows.UTF16PtrFromString(path); err == nil {
			_ = windows.MoveFileEx(p, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT)
		}
	}
}
