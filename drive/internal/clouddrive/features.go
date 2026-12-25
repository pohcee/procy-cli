//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import "github.com/pohcee/procy-cli/drive/internal/drive"

// Built tells whether this program has cloud drives.
const Built = true

// checkSystem is drive.CheckSystem; tests replace it.
var checkSystem = drive.CheckSystem

// Features are what `procy storage capabilities` says this device can do: "drive" where a drive can be mounted now
// (Linux: /dev/fuse and fusermount3; Windows: WinFsp).
func Features() []string {
	if err := checkSystem(); err != nil {
		return []string{}
	}
	return []string{"drive"}
}

// Why tells why there are no drives here, or "".
func Why() string {
	if err := checkSystem(); err != nil {
		return err.Error()
	}
	return ""
}
