// Package devicesvc finds the device client (rport) of this computer, its service and its supervised updater, for
// procy service. It drives what exists: the service manager as the update supervisor does, and the server's update
// script as the Client update library entry runs it. It never writes the client, procy or rport.conf, and it never
// reads a person's session: as root it takes the server only from its command line or from procy.json.
package devicesvc

import "io/fs"

// Exit codes of procy service.
const (
	ExitOK             = 0  // done; update --status: success
	ExitError          = 1  // error
	ExitUsage          = 2  // usage
	ExitRunning        = 10 // an update is running
	ExitRolledBack     = 11 // the last update was rolled back
	ExitRollbackFailed = 12 // the last update's rollback failed
	ExitNoUpdate       = 13 // no update recorded
)

// Service states of Manager.Status.
const (
	Running = "running"
	Stopped = "stopped"
	Missing = "missing"
)

// errNotExist is fs.ErrNotExist.
var errNotExist = fs.ErrNotExist

// DocsInstall is the page for systems without an installer.
const DocsInstall = "https://procy.sh/docs/devices/install-and-run-a-client/"
