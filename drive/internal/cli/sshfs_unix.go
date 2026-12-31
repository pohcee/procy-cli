//go:build !windows

package cli

import (
	"context"
	"os"
	"strings"
)

const usageSSHFS = `Usage: $0 <remote> <local_mount_point>
  Mount a remote Procy client directory locally via SSHFS.
  --path PATH How the connection goes, first of the options: relay, direct-first or direct (see procy help connect).
  -h, --help  Show this help message.
  Remote must be specified as <client_name>:/remote/path
  Example: $0 client-1:/home/user /mnt/remote
`

func (a *app) unixSSHFS(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			return a.peopleUsage(a.out, "sshfs", usageSSHFS, true)
		case "--": // ends the options, for a device whose name begins with "-"
			args = args[1:]
		}
	}
	if len(args) != 2 {
		return a.peopleUsage(a.out, "sshfs", usageSSHFS, false)
	}
	client, path, ok := strings.Cut(args[0], ":")
	if !ok {
		a.note("Error: Remote must be in the format <client_name>:/remote/path")
		return a.peopleUsage(a.out, "sshfs", usageSSHFS, false)
	}
	where := args[1]
	if st, err := os.Stat(where); err != nil || !st.IsDir() {
		a.note("Error: Local mount point '%s' is not a directory or does not exist.", where)
		return exitWith(1)
	}
	v, env, err := a.sshWay(ctx, client, "sshfs")
	if err != nil {
		return err
	}
	// No SSH keys stored in Procy (sshkeys_unix.go): sshfs stays after procy has ended, and their agent would not.
	options := v.options("-p")
	if v.proxy != "" { // sshfs splits -o at commas; a backslash escapes
		options[1] = strings.NewReplacer(`\`, `\\`, ",", `\,`).Replace(options[1])
	}
	a.note("sshfs: mounting %s:%s to %s", client, path, where)
	return replaceSelf(join([]string{"sshfs"}, options, noHostKeys,
		[]string{"-o", "reconnect", "-o", "ServerAliveInterval=15", v.target() + ":" + path, where}), env)
}
