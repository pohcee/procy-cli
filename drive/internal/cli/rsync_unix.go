//go:build !windows

package cli

import (
	"context"
	"strings"
)

const usageRsync = `Usage: $0 [-d] <source> <destination>
  Sync files between local and a remote Procy client using rsync over SSH.
  -d  Delete files in destination that do not exist in source.
  --path PATH How the connection goes, first of the options: relay, direct-first or direct (see procy help connect).
  -h, --help  Show this help message.
  Remote path must be specified as <client_name>:<path>
  Example: $0 ./local-dir/ client-1:/remote/dir/
  Example: $0 -d client-1:/remote/dir/ ./local-dir/
`

func (a *app) unixRsync(ctx context.Context, args []string) error {
	usage := func() error { return a.peopleUsage(a.out, "rsync", usageRsync, false) }
	help := func() error { return a.peopleUsage(a.out, "rsync", usageRsync, true) }
	if len(args) > 0 && args[0] == "--help" {
		return help()
	}
	remove := false
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		letters := args[0][1:]
		args = args[1:]
		if letters == "-" {
			break
		}
		for _, c := range letters {
			switch c {
			case 'd':
				remove = true
			case 'h':
				return help()
			default:
				return usage()
			}
		}
	}
	if len(args) != 2 {
		return usage()
	}
	c, err := a.copyArgs(args[0], args[1], "/path/to/dir", usage)
	if err != nil {
		return err
	}
	v, env, err := a.sshWay(ctx, c.client, "rsync")
	if err != nil {
		return err
	}
	a.offerKeys(ctx, v, false)
	options := []string{"rsync", "-a", "--info=progress2"}
	if remove {
		options = append(options, "--delete")
	}
	return c.run(ctx, a.err, "syncing", append(options, "-e", v.rsyncShell()), v, env)
}

// rsyncShell is the ssh command for rsync's -e. rsync splits it into words itself: in "...", a " is written "" and a
// backslash is itself.
func (v *sshVia) rsyncShell() string {
	options := v.options("-p")
	if v.proxy != "" {
		options[1] = `"` + strings.ReplaceAll(options[1], `"`, `""`) + `"`
	}
	return strings.Join(join([]string{"ssh"}, options, noHostKeys), " ")
}
