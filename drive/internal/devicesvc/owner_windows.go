package devicesvc

import (
	"fmt"
	"io/fs"

	"golang.org/x/sys/windows"
)

func fileOwner(fs.FileInfo) int { return 0 }

// Rights that change a file or who may change it.
const writeRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES |
	windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE | windows.GENERIC_WRITE | windows.GENERIC_ALL

// adminSIDs may write procy.json: SYSTEM, Administrators, TrustedInstaller.
var adminSIDs = []string{"S-1-5-18", "S-1-5-32-544", "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"}

func isAdminSID(sid *windows.SID) bool {
	for _, s := range adminSIDs {
		if sid.String() == s {
			return true
		}
	}
	return false
}

// windowsACLTrusted refuses procy.json if its owner isn't an administrator account, or if anybody else may write it.
func windowsACLTrusted(path string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if !isAdminSID(owner) {
		return fmt.Errorf("%s isn't owned by SYSTEM or Administrators; not used", path)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if dacl == nil {
		return fmt.Errorf("%s can be changed by everyone; not used", path)
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 ||
			ace.Mask&writeRights == 0 {
			continue
		}
		sid := (*windows.SID)(unsafePointer(&ace.SidStart))
		if !isAdminSID(sid) {
			return fmt.Errorf("%s can be changed by %s; not used", path, sid.String())
		}
	}
	return nil
}
