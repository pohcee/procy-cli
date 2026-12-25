package cli

import (
	"context"
	"encoding/json"

	"github.com/pohcee/procy-server/share/storage"

	"github.com/pohcee/procy-cli/drive/internal/clouddrive"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

// storageInternal tells whether a command is one that the device's Procy client (rport) starts: procy storage drive
// and procy storage capabilities. They aren't in the help.
func storageInternal(command string, rest []string) bool {
	return command == "storage" && len(rest) > 0 && (rest[0] == "drive" || rest[0] == "capabilities")
}

func (a *app) storageDevice(ctx context.Context, sub string, args []string) error {
	if sub == "capabilities" {
		if len(args) > 0 {
			return people.Failf("procy storage capabilities takes no arguments.")
		}
		return json.NewEncoder(a.out).Encode(storage.HelperCapabilities{
			Version: storage.HelperVersion, Procy: Version, Features: clouddrive.Features(),
		})
	}
	if len(args) > 0 {
		return people.Failf("procy storage drive takes no arguments: it reads its settings on stdin.")
	}
	return a.storageDrive(ctx)
}
