package cli

import (
	"slices"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// deviceAccounts are the accounts the device client runs as: rport, and the User= of its systemd unit (the
// installer's -a picks another one).
func deviceAccounts(s devicesvc.System) []string {
	names := []string{"rport"}
	for _, unit := range []string{"/etc/systemd/system/rport.service", "/lib/systemd/system/rport.service", "/usr/lib/systemd/system/rport.service"} {
		b, err := s.ReadFile(unit)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "User="); ok && v != "" {
				names = append(names, strings.TrimSpace(v))
			}
		}
	}
	return names
}

// notDeviceAccount refuses a person's sign-in in the account of the device client: its credential and a person's
// session are never in the same place.
func notDeviceAccount() error {
	name, system, err := currentAccount()
	if err != nil {
		return nil // can't tell
	}
	if system {
		name = "Local System"
	} else if !slices.Contains(deviceAccounts(deviceSystem), name) {
		return nil
	}
	return people.Failf("procy login doesn't run as the device client's account (%s). Sign in as yourself.", name)
}
