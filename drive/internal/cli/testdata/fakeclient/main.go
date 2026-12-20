// Command fakeclient is a Windows service named rport, as the Procy client is, for tests.
//go:build windows

package main

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows/svc"
)

type client struct{}

// Execute ends slowly, as a client that closes its connections.
func (client) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop}
	for r := range requests {
		switch r.Cmd {
		case svc.Interrogate:
			status <- r.CurrentStatus
		case svc.Stop:
			status <- svc.Status{State: svc.StopPending}
			time.Sleep(3 * time.Second)
			return false, 0
		}
	}
	return false, 0
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("version 0.0.1")
		return
	}
	_ = svc.Run("rport", client{})
}
