//go:build !windows

package devicesvc

import "os"

func isAdmin() bool { return os.Geteuid() == 0 }

// hostSCM is nil: only Windows has a service control manager.
var hostSCM func() Manager
