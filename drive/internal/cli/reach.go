package cli

import (
	"context"
	"maps"
	"os"
	"strconv"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/tunnel"
)

// reachCommands are those that connect to a device. On Windows ssh, scp and rdp are in deviceCommands, for the
// programs of Windows; rsync and sshfs aren't there.
func (a *app) reachCommands() map[string]func(context.Context, []string) error {
	all := map[string]func(context.Context, []string) error{"tunnel": a.tunnel}
	maps.Copy(all, a.unixReach())
	return all
}

const usageTunnel = `Usage: $0 <client_name> [remote_port] [remote_host]
  Create or reuse a tunnel for a Procy client.

  With no remote_host, creates an SSH tunnel to the client itself:
    prints: <ssh-user>|<tunnel-host>|<tunnel-port>

  With remote_host, forwards through the client to another host reachable
  on the client's network (e.g. a device on its LAN):
    prints: <tunnel-host>|<tunnel-port>

  remote_port defaults to 22. For 3389 (remote desktop) no SSH username is
  needed, and <ssh-user> is empty.
  -h, --help  Show this help message.
`

func (a *app) tunnel(ctx context.Context, args []string) error {
	asked := len(args) > 0 && (args[0] == "-h" || args[0] == "--help")
	if asked || len(args) < 1 || len(args) > 3 {
		return a.peopleUsage(a.err, "tunnel", usageTunnel, asked)
	}
	args = append(args, "", "")
	q := tunnel.Asked{Device: args[0], Host: args[2], Fallback: os.Getenv(envFallback) != ""}
	t, err := a.openTunnel(ctx, a.choice, sayTo(a.err), q, args[1])
	if err != nil {
		return err
	}
	if q.Host != "" {
		a.say("%s|%d", t.Host, t.Port)
	} else {
		a.say("%s|%s|%d", t.User, t.Host, t.Port)
	}
	return nil
}

// envFallback is set by the Bash commands for their procy tunnel (see tunnel.Asked).
const envFallback = "PROCY_TUNNEL_FALLBACK"

// openTunnel opens or reuses a tunnel. The port is as the person wrote it; "" is 22.
func (a *app) openTunnel(ctx context.Context, c auth.Choice, to said, q tunnel.Asked, port string) (*tunnel.Ready, error) {
	if port == "" {
		port = "22"
	}
	if strings.Trim(port, "0123456789") != "" {
		return nil, people.Failf("Invalid remote_port '%s': must be an integer between 1 and 65535.", port)
	}
	var err error
	if q.Port, err = strconv.Atoi(port); err != nil || q.Port < 1 || q.Port > 65535 {
		return nil, people.Failf("Invalid remote_port '%s': must be between 1 and 65535.", port)
	}
	l, err := to.signIn(ctx, c)
	if err != nil {
		return nil, err
	}
	return tunnel.Find(ctx, l, q)
}
