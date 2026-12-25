//go:build !windows

package cli

// Adding the SSH keys stored in Procy to a device, as ssh-copy-id does, so that its password isn't asked again:
// procy ssh --copy-key DEVICE does it at once; procy ssh opening a shell at a terminal offers it when the device
// accepts none of the keys and would ask for a password. Only through connect, with the agent of the stored keys
// (sshkeys_unix.go). What it learns (the device accepts the keys, or the person didn't want them added) is kept in
// ssh-keys-on-devices.json, so that a device is tried and asked about once. Nothing that goes wrong while offering is
// an error: ssh then runs as before.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/sshkeys"
)

// What ssh-keys-on-devices.json says of a device and its user.
const (
	keysAccepted = "accepted" // a key is accepted: nothing to try or offer
	keysDeclined = "declined" // the person didn't want the keys added: not asked again
)

const keyMemoryFile = "ssh-keys-on-devices.json"

// keyMemory is ssh-keys-on-devices.json: for "server device user", keysAccepted or keysDeclined.
type keyMemory map[string]string

func keyMemoryPath() (string, error) {
	dir, err := auth.ConfigDir()
	return filepath.Join(dir, keyMemoryFile), err
}

// loadKeyMemory reads the file; empty if it can't.
func loadKeyMemory() keyMemory {
	m := keyMemory{}
	path, err := keyMemoryPath()
	if err != nil {
		return m
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: procy's own file
	if err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// remember writes what is known of the device, keeping what another procy may have written meanwhile.
func remember(key, value string) error {
	path, err := keyMemoryPath()
	if err != nil {
		return err
	}
	m := loadKeyMemory()
	m[key] = value
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), keyMemoryFile+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// memoryKey names the device and its user in ssh-keys-on-devices.json.
func (v *sshVia) memoryKey() string { return v.login.Host + " " + v.id + " " + v.user }

// quiet is the way without the line of connect about the connection, for the connections of this file.
func (v *sshVia) quiet() *sshVia {
	q := *v
	q.proxy = v.quietProxy
	return &q
}

// sshQuiet are the options of ssh for the connections of this file: no host keys, and only errors said.
var sshQuiet = []string{"-o", "UserKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=no", "-o", "LogLevel=error", "-T"}

// deniedMethods reads ssh's "Permission denied (publickey,password)." for the ways the device accepts.
var deniedMethods = regexp.MustCompile(`Permission denied \(([a-z0-9@.,-]*)\)`)

// probeKeys tries the keys alone, asking nothing but a stored key's passphrase. It tells whether the device accepts
// one, else the ways that it accepts, as ssh says them.
func probeKeys(ctx context.Context, v *sshVia, env []string) (bool, []string, error) {
	args := join([]string{"ssh"}, v.quiet().options("-p"), sshQuiet,
		[]string{"-o", "BatchMode=yes", "-o", "PreferredAuthentications=publickey", "--", v.target(), "exit 0"})
	var errs bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // G204: no shell
	cmd.Stderr, cmd.Env = &errs, env
	err := cmd.Run()
	if err == nil {
		return true, nil, nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false, nil, err
	}
	if ee.ExitCode() != 255 {
		return true, nil, nil // signed in: the command's status is the device's shell's
	}
	m := deniedMethods.FindStringSubmatch(errs.String())
	if m == nil {
		return false, nil, fmt.Errorf("ssh: %s", strings.TrimSpace(people.Printable(errs.String())))
	}
	return false, strings.Split(m[1], ","), nil
}

// addKeysScript adds the lines it reads to ~/.ssh/authorized_keys on the device, each once, and says + for one it
// added and = for one that was there. One line, for a login shell of any kind: sh does it.
const addKeysScript = `exec sh -c 'umask 077; cd || exit 1; mkdir -p .ssh || exit 1; f=.ssh/authorized_keys; ` +
	`if [ -s "$f" ] && [ -n "$(tail -c 1 "$f")" ]; then echo >>"$f" || exit 1; fi; ` +
	`while read -r t k c; do [ -n "$k" ] || continue; ` +
	`if grep -qF "$t $k" "$f" 2>/dev/null; then echo =; else printf "%s %s %s\n" "$t" "$k" "$c" >>"$f" || exit 1; echo +; fi; done; ` +
	`if command -v restorecon >/dev/null 2>&1; then restorecon -F .ssh "$f" >/dev/null 2>&1; fi; exit 0'`

// safeComment keeps what an authorized_keys comment may have of a key's name.
var safeComment = regexp.MustCompile(`[^A-Za-z0-9._@+]+`)

// authorizedLine is the line of authorized_keys for a stored key: its type and key, and procy:NAME.
func authorizedLine(k sshkeys.Key) (string, error) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.PublicKey))
	if err != nil {
		return "", err
	}
	name := strings.Trim(safeComment.ReplaceAllString(k.Name, "-"), "-")
	if name == "" {
		name = "key"
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " procy:" + name, nil
}

// copyKeys adds the stored keys to the device: ssh asks for the password, if it needs one, on the terminal. It returns
// how many were added and how many were there.
func (a *app) copyKeys(ctx context.Context, v *sshVia, env []string) (added, there int, err error) {
	var in strings.Builder
	for _, k := range v.keys.list {
		line, err := authorizedLine(k)
		if err != nil {
			continue // not offered either (sshkeys.Server.Keys)
		}
		in.WriteString(line + "\n")
	}
	args := join([]string{"ssh"}, v.quiet().options("-p"), sshQuiet, []string{"--", v.target(), addKeysScript})
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // G204: no shell; the script is this file's
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Env = strings.NewReader(in.String()), &out, a.err, env
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return 0, 0, fmt.Errorf("ssh ended with status %d", ee.ExitCode())
		}
		return 0, 0, err
	}
	for line := range strings.Lines(out.String()) {
		switch strings.TrimSpace(line) {
		case "+":
			added++
		case "=":
			there++
		}
	}
	if added+there == 0 {
		return 0, 0, errors.New("the device didn't say that it has them")
	}
	return added, there, nil
}

// keyNames are the stored keys' names, for a message: "laptop", or keys "laptop", "work".
func (v *sshVia) keyNames() string {
	var names []string
	for _, k := range v.keys.list {
		names = append(names, fmt.Sprintf("%q", k.Name))
	}
	if len(names) == 1 {
		return "key " + names[0]
	}
	return "keys " + strings.Join(names, ", ")
}

// copyKeyCommand is procy ssh --copy-key: the keys are added at once, without trying them first.
func (a *app) copyKeyCommand(ctx context.Context, name string, v *sshVia, env []string) error {
	if v.keys == nil {
		return people.Failf("No SSH key stored in Procy can be added to %s; %s ssh -v --copy-key %s says why.", name, a.name, name)
	}
	defer v.keys.close()
	added, there, err := a.copyKeys(ctx, v, env)
	if err != nil {
		return people.Failf("Your SSH %s stored in Procy weren't added to %s: %v.", v.keyNames(), name, err)
	}
	_ = remember(v.memoryKey(), keysAccepted)
	a.say("%s", keysSaid(v, name, added, there))
	return nil
}

func keysSaid(v *sshVia, name string, added, there int) string {
	if added == 0 {
		return fmt.Sprintf("%s on %s already has your SSH %s stored in Procy.", v.user, name, v.keyNames())
	}
	return fmt.Sprintf("Added your SSH %s stored in Procy for %s on %s: ssh signs in with it from now on, without the password.", v.keyNames(), v.user, name)
}

// offerCopy is for procy ssh opening a shell at a terminal, with the stored keys offered: if the device accepts none
// of them but a password, it asks the person whether to add them, and does.
func (a *app) offerCopy(ctx context.Context, name string, v *sshVia, env []string, verbose bool) {
	tell := verboseTo(a.err, verbose)
	if v.keys == nil || v.login == nil || v.quietProxy == "" {
		return
	}
	key := v.memoryKey()
	switch loadKeyMemory()[key] {
	case keysAccepted:
		tell("%s on %s accepted an SSH key before: not tried first", v.user, name)
		return
	case keysDeclined:
		tell("You didn't want the SSH keys stored in Procy added to %s: not asked again (%s ssh --copy-key %s adds them)", name, a.name, name)
		return
	}
	ok, methods, err := probeKeys(ctx, v, env)
	switch {
	case err != nil:
		tell("Can't tell whether %s accepts the SSH keys stored in Procy: %v", name, err)
		return
	case ok:
		tell("%s on %s accepts an SSH key", v.user, name)
		_ = remember(key, keysAccepted)
		return
	case !hasMethod(methods, "publickey") || !hasMethod(methods, "password") && !hasMethod(methods, "keyboard-interactive"):
		tell("%s doesn't accept the SSH keys stored in Procy, and can't have them added with a password (%s)", name, strings.Join(methods, ","))
		return
	}
	question := fmt.Sprintf("%s on %s doesn't accept your SSH %s stored in Procy, so it asks for a password.\n"+
		"Add the key there (as ssh-copy-id does)? You type the password once now, and not again. [Y/n] ", v.user, name, v.keyNames())
	if !a.confirmYes(question) {
		_ = remember(key, keysDeclined)
		a.note("Not added; %s ssh --copy-key %s adds it later.", a.name, name)
		return
	}
	added, there, err := a.copyKeys(ctx, v, env)
	if err != nil {
		a.note("Your SSH %s wasn't added: %v. Signing in with the password.", v.keyNames(), err)
		return
	}
	_ = remember(key, keysAccepted)
	a.note("%s", keysSaid(v, name, added, there))
}

func hasMethod(methods []string, m string) bool {
	for _, x := range methods {
		if x == m {
			return true
		}
	}
	return false
}

// confirmYes asks a question at the terminal; yes unless the answer is no. No terminal: no.
func (a *app) confirmYes(question string) bool {
	if a.terminal == nil {
		return false
	}
	in, done, err := a.terminal()
	if err != nil {
		return false
	}
	defer done()
	_, _ = fmt.Fprint(a.err, question)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		_, _ = fmt.Fprintln(a.err)
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "" || answer == "y" || answer == "yes"
}
