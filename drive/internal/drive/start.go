//go:build linux || windows

package drive

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// Command is the hidden command that runs a drive. Its argument is the key.
const Command = "__drive"

const maxLog = 2 << 20

// OpenLog opens the log of a drive, and drops one that got long.
func OpenLog(key string) (*os.File, error) {
	dir, err := Dir(key)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "log")
	if st, err := os.Stat(path); err == nil && st.Size() > maxLog {
		_ = os.Rename(path, path+".old")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: our own folder
}

// Start runs a drive in the background. What is secret goes through a pipe, so that no list of programs shows it.
func Start(key, secret string, attended bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := OpenLog(key)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	args := []string{Command, key}
	if attended {
		args = append(args, "attended")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	err = startBackground(func() *exec.Cmd {
		cmd := exec.Command(exe, args...) //nolint:gosec // G204: ourselves
		cmd.Stdin, cmd.Stderr = r, log
		return cmd
	})
	if err != nil {
		_ = w.Close()
		return errors.Join(errors.New("the drive's program can't be started"), err)
	}
	err = json.NewEncoder(w).Encode(secret)
	return errors.Join(err, w.Close())
}

// startFirst starts the first command that can be started.
func startFirst(commands ...func() *exec.Cmd) (err error) {
	for _, command := range commands {
		if err = command().Start(); err == nil || !errors.Is(err, os.ErrPermission) {
			return err
		}
	}
	return err
}

// ReadSecret takes what Start sent.
func ReadSecret(r io.Reader) (secret string) {
	_ = json.NewDecoder(io.LimitReader(r, 64<<10)).Decode(&secret)
	return secret
}
