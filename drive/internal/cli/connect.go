package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/signal"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/again"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
)

const usageConnect = `Usage: NAME connect --stdio [options] [--] DEVICE [HOST:]PORT
       NAME connect --check [--end-to-end] [--] DEVICE [HOST:]PORT

Connects standard input and output to a port of a device, or of a computer it reaches, through the Procy server,
signed in as you. For an SSH client:

  ssh -o ProxyCommand="NAME connect --stdio --scheme ssh -- web-01 22" user@web-01

DEVICE is a name or an id in Procy; HOST is 127.0.0.1 unless you give one.

Options:
  --stdio         Use standard input and output.
  --check         Only ask the server whether you may connect, and print its answer as JSON.
  --end-to-end    Only connect if it is encrypted from this computer to the device (also PROCY_END_TO_END=1).
  --path PATH     How the connection goes: relay (through the Procy server, encrypted to the device), direct-first (from
                  this computer straight to the device when the networks allow it, else relay) or direct (only
                  straight). Default: PROCY_PATH, else what your organization chose.
  --scheme S      What the connection is for, as Tunnel Activity shows it: ssh, rdp, scp, rsync, sshfs or forward.
  --quiet         Say nothing about the connection, unless it isn't encrypted to the device.
  --wait SECONDS  How long to wait while connecting when the server or the device is away for a moment (a restart,
                  an update): 60 unless PROCY_CONNECT_WAIT says another time; 0 doesn't wait. A device that has
                  been offline for longer isn't waited for. --check waits only with --wait or PROCY_CONNECT_WAIT.

A direct connection needs UDP out of both networks, and no open port on either side. The server introduces the two ends
and still ends the connection when your access ends; it doesn't see or carry the bytes. When a direct connection to a
device failed, direct-first doesn't wait for one again for two minutes.

A connection encrypted to the device goes on after a short break of its way (a server restart, the network, this
computer sleeping) when the server and the device's Procy client can: the device holds it for a while (90 s unless its
settings say otherwise), and procy connects again by itself. Pauses over 3 s are said on standard error.
PROCY_RESUME=0 turns this off; PROCY_CONNECT_WAIT doesn't change it.

Exit status: 0 done, 1 error, 2 refused, 3 the server can't do this yet, 4 not encrypted to the device with --end-to-end,
5 no direct connection with --path direct.
`

// connectArgs reads DEVICE [HOST:]PORT.
func connectArgs(words []string, o *connect.Options) error {
	if len(words) != 2 {
		return errUsage
	}
	o.Device = words[0]
	var err error
	o.Host, o.Port, err = connect.ParseTarget(words[1])
	return err
}

func (a *app) connect(ctx context.Context, p *params) error {
	var stdio, check bool
	var wait *time.Duration
	o := connect.Options{}
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--stdio":
			stdio = true
		case "--check":
			check = true
		case "--end-to-end":
			o.EndToEnd = true
		case "--quiet":
			o.Quiet = true
		case "--scheme":
			o.Scheme, err = p.value(name)
		case "--wait":
			var v string
			var d time.Duration
			if v, err = p.value(name); err == nil {
				d, err = waitOption(v)
				wait = &d
			}
		default:
			return a.global(p, name)
		}
		return true, err
	})
	if err != nil {
		return err
	}
	if err := connectArgs(p.words, &o); err != nil || stdio == check {
		if err != nil && !errors.Is(err, errUsage) {
			return err
		}
		_ = a.help("connect")
		return errUsage
	}
	if o.Scheme == "" {
		o.Scheme = map[int]string{22: "ssh", 3389: "rdp"}[o.Port]
	}
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return err
	}
	limit, err := patience(wait)
	if err != nil {
		return err
	}
	if check {
		// At once, as always, unless a wait was asked for: procy ssh, scp, rsync and sshfs ask for one.
		if _, set, _ := again.Wait(); wait == nil && !set {
			limit = 0
		}
		info, err := connect.CheckWaiting(ctx, au, o, connect.Patience{Limit: limit, Out: a.err})
		if info.ClientID != "" {
			b, _ := json.Marshal(info)
			a.say("%s", b)
		}
		return err
	}
	o.Out = a.err
	// ssh ends its ProxyCommand with SIGHUP: the connection is closed as for Ctrl+C, so that a paused one ends on the
	// device at once instead of being held there.
	outer := ctx
	ctx, stopHangUp := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stopHangUp()
	// Only the opening is tried again: once a byte has passed, a lost connection ends this one (procy ssh, scp and
	// rsync decide what to do then, by the report).
	p2 := connect.Patience{Limit: limit, Out: a.err}
	d, err := connect.PrepareWaiting(ctx, au, o, p2, false)
	if err != nil {
		reportEnd(false, connect.Classify(err), connectError(err))
		return err
	}
	s, err := d.OpenWaiting(ctx, p2)
	if err != nil {
		reportEnd(false, connect.Classify(err), connectError(err))
		return err
	}
	reportLine("open")
	defer func() { _ = s.Close() }()
	sent, err := pipe(ctx, s, a.in, a.out)
	if s.Resumable() {
		// The device's side ended. A program such as ssh ends its side a moment later: then the stream ends
		// cleanly, after its last acknowledgements (for a moment at most, also when its way is down just then).
		if err == nil {
			select {
			case <-sent:
			case <-time.After(time.Second):
			}
		}
		_ = s.Close()
	}
	kind, e := s.End()
	if ctx.Err() != nil {
		kind, e = connect.Closed, nil
	}
	reportEnd(true, kind, e)
	if kind == connect.Passing {
		err = &connect.Error{Exit: connect.ExitError, Code: e.Code, Message: lostMessage(s.Info.ClientName, e.Message)}
	} else if ctx.Err() != nil && outer.Err() == nil {
		return nil // SIGHUP: ssh is done with its ProxyCommand
	}
	if ctx.Err() != nil {
		return err
	}
	return a.endedError(err)
}

// endedError shows the error of a connection that was open, like the lines about a pause: ssh may have its terminal in
// raw mode, where a line ends with \r\n and starts on a line of its own.
func (a *app) endedError(err error) error {
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Exit == 0 {
		return err
	}
	connect.WriteNote(a.err, "Error: "+plain(err.Error()))
	return exitWith(ce.Exit)
}

// connectError is err as a *connect.Error, or nil.
func connectError(err error) *connect.Error {
	var e *connect.Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// pipe copies in to s and s to out, until s ends: an end of in only ends this computer's direction. sent is closed
// when in has ended and s was told so.
func pipe(ctx context.Context, s interface {
	io.ReadWriteCloser
	CloseWrite() error
}, in io.Reader, out io.Writer) (sent <-chan struct{}, err error) {
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		_, _ = io.Copy(s, in)
		_ = s.CloseWrite()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(out, s)
		done <- err
	}()
	select {
	case err := <-done:
		return wrote, err
	case <-ctx.Done():
		_ = s.Close()
		return wrote, ctx.Err()
	}
}
