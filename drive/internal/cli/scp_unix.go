//go:build !windows

package cli

import "context"

const usageUnixSCP = `Usage: $0 <source> <destination>
  Copy files between local and a remote Procy client.
  --path PATH How the connection goes, first of the options: relay, direct-first or direct (see procy help connect).
  -h, --help  Show this help message.
  Remote path must be specified as <client_name>:<path>
  Example: $0 local.txt client-1:/remote/path/local.txt
  Example: $0 client-1:/remote/path/file.txt /local/path/
`

func (a *app) unixSCP(ctx context.Context, args []string) error {
	usage := func() error { return a.peopleUsage(a.out, "scp", usageUnixSCP, false) }
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		return a.peopleUsage(a.out, "scp", usageUnixSCP, true)
	}
	if len(args) > 0 && args[0] == "--" { // ends the options, for a device whose name begins with "-"
		args = args[1:]
	}
	if len(args) != 2 {
		return usage()
	}
	c, err := a.copyArgs(args[0], args[1], "/path/to/file", usage)
	if err != nil {
		return err
	}
	v, env, err := a.sshWay(ctx, c.client, "scp")
	if err != nil {
		return err
	}
	a.offerKeys(ctx, v, false)
	return c.run(ctx, a.err, "copying", join([]string{"scp", "-r"}, v.options("-P"), noHostKeys), v, env)
}
