package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
)

const usageRDP = `Usage: NAME rdp [-u USER] [--] DEVICE [PORT] [HOST]

Opens Remote Desktop Connection on a device, or with HOST on a computer that the device reaches. PORT is 3389 unless
you give one. Remote Desktop connects to a random port of this computer that Procy forwards, signed in as you, while
it is open: no port is opened on the server.

  -u, --user USER  Sign in as USER (DOMAIN\user works too). Else the username of the device's default Remote Desktop
                   credential, if it has one. Remote Desktop asks for the password.
  --path PATH      How the connection goes, first of the options: relay, direct-first or direct (see NAME help connect).
`

// rdpProgram runs the remote desktop program on an address and returns when it has ended (rdp_windows.go).
var rdpProgram = remoteDesktop

func (a *app) rdp(ctx context.Context, args []string) error {
	var user string
	words, err := a.words(args, usageRDP, map[string]*string{"-u": &user, "--user": &user}, nil)
	if err != nil || len(words) < 1 || len(words) > 3 {
		return cmpErr(err, a, usageRDP)
	}
	port, host := "3389", ""
	if len(words) > 1 {
		port = words[1]
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%q isn't a port", port)
	}
	target := port
	if len(words) > 2 {
		host = words[2]
		target = net.JoinHostPort(host, port)
	}
	if _, err := exec.LookPath("mstsc.exe"); err != nil && osName() == "windows" {
		return errors.New("remote Desktop Connection (mstsc.exe) isn't on this computer")
	}
	d, err := a.device(ctx, words[0])
	if err != nil {
		return err
	}
	if user == "" && host == "" {
		user = d.rdpUsername(ctx)
	}
	f, err := a.startForward(ctx, "rdp", d.id, target)
	if err != nil {
		return err
	}
	defer f.stop()
	if user != "" {
		a.note("Sign in as: %s", plain(user))
	}
	return rdpProgram(ctx, "127.0.0.1:"+strconv.Itoa(f.port))
}

// rdpUsername is the username of the device's default Remote Desktop credential, or nothing: it only saves typing.
func (d *device) rdpUsername(ctx context.Context) string {
	all, err := d.s.Credentials(ctx, d.id)
	if err != nil {
		return ""
	}
	for _, c := range all {
		if c.Type == "rdp" && c.Default && c.Username != "" {
			return c.Account()
		}
	}
	return ""
}
