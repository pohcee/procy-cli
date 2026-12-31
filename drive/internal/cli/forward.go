package cli

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/forward"
)

const usageForward = `Usage: NAME forward [options] [--] DEVICE [HOST:]PORT

Makes a port of a device, or of a computer it reaches, a port of this computer, through the Procy server and signed
in as you. Each connection to localhost:PORT here is one to the device; nothing listens on the network.

  NAME forward erp-gateway 11112               localhost:11112 to port 11112 of the device
  NAME forward --local 8443 web-01 10.0.0.5:443

DEVICE is a name or an id in Procy; HOST is 127.0.0.1 unless you give one.

Options:
  --local PORT    The port on this computer; else the same as the device's. 0: one that is free.
  --end-to-end    Only connect if it is encrypted from this computer to the device (also PROCY_END_TO_END=1).
  --path PATH     How the connections go: relay (through the Procy server, encrypted to the device), direct-first (from
                  this computer straight to the device when the networks allow it, else relay) or direct (only
                  straight). Default: PROCY_PATH, else what your organization chose.
  --print-port    Write the port alone on the first line of standard output, and the rest on standard error.
  --scheme S      What the connections are for, as Tunnel Activity shows them: ssh, rdp, scp, rsync, sshfs or forward.
  --wait SECONDS  How long to wait when the server or the device is away for a moment (a restart, an update): 60
                  unless PROCY_CONNECT_WAIT says another time; 0 doesn't wait.

The forward stays until Ctrl+C, your sign-out, the loss of your access, or a refusal by the device or its settings.
When the server or the device is away for a moment, open connections pause and go on where the server and the
device's Procy client can (else they end), and new ones wait for it (up to --wait). PROCY_RESUME=0: no pauses.

Exit status: 0 done, 1 error, 2 refused, 3 the server can't do this yet, 4 not encrypted to the device with --end-to-end,
5 no direct connection with --path direct.
`

func (a *app) forward(ctx context.Context, p *params) error {
	o := forward.Options{Local: -1}
	printPort := false
	var wait *time.Duration
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--end-to-end":
			o.EndToEnd = true
		case "--print-port":
			printPort = true
		case "--scheme":
			o.Scheme, err = p.value(name)
		case "--wait":
			var v string
			var d time.Duration
			if v, err = p.value(name); err == nil {
				d, err = waitOption(v)
				wait = &d
			}
		case "--local":
			var v string
			if v, err = p.value(name); err == nil {
				if o.Local, err = strconv.Atoi(v); err != nil || o.Local < 0 || o.Local > 65535 {
					err = errors.New("--local has to be a port from 0 to 65535")
				}
			}
		default:
			return a.global(p, name)
		}
		return true, err
	})
	if err != nil {
		return err
	}
	if err := connectArgs(p.words, &o.Options); err != nil {
		if errors.Is(err, errUsage) {
			_ = a.help("forward")
		}
		return err
	}
	if o.Local < 0 {
		o.Local = o.Port
	}
	if o.Wait, err = patience(wait); err != nil {
		return err
	}
	o.Out, o.Notes = a.out, a.err
	if printPort {
		o.Out = a.err
	}
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return err
	}
	f, err := forward.Listen(ctx, au, o)
	if err != nil {
		return err
	}
	if printPort {
		a.say("%d", f.Port)
	}
	err = f.Serve(ctx)
	if err == nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var e *connect.Error
	if errors.As(err, &e) {
		return e // its message is said already
	}
	return err
}
