package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
)

// Stopping, restarting and removing the client may take away the connection, the terminal and all programs of the
// person who asked for it. So a procy of its own does it, which nothing of that ends (the worker), and this one shows
// what it says for as long as it is there itself. They share a folder that is root's alone:
//
//	started   the worker made it: it is at work. Only one can.
//	output    what it says
//	result    its exit status and a newline, at the end
const (
	workerStarted = "started"
	workerOutput  = "output"
	workerResult  = "result"
)

var (
	// workerAppear is how long a way to start the worker may take, until the next one is tried.
	workerAppear = 10 * time.Second
	// workerStay is how long the worker's folder stays for the procy that shows the result.
	workerStay = 30 * time.Second
	// workerEvery is how often they look.
	workerEvery = 100 * time.Millisecond
	// ignoreSignals is for the worker's own process, not for tests.
	ignoreSignals = func() { signal.Ignore(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP) }
)

// shower shows a file that grows.
type shower struct {
	file   string
	out    io.Writer
	offset int64
}

func (s *shower) more() {
	f, err := os.Open(s.file)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(s.offset, io.SeekStart); err != nil {
		return
	}
	n, _ := io.Copy(s.out, f)
	s.offset += n
}

// detached has a worker do the command, and shows what it does.
func (a *app) detached(ctx context.Context, s devicesvc.System, o *serviceArgs) error {
	exe, err := executable()
	if err != nil {
		return err
	}
	dir, err := s.PrivateDir()
	if err != nil {
		return err
	}
	if s.GOOS == "windows" && o.sub == "uninstall" {
		// The uninstall deletes the folder of this program, which Windows doesn't allow while it runs.
		if exe, err = copyProgram(exe, dir); err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
	}
	args := append([]string{"service", workerOption, dir}, o.args...)
	if err := a.startWorker(ctx, s, dir, exe, args); err != nil {
		_ = os.RemoveAll(dir) // one that still comes can't start without it
		return err
	}
	show := &shower{file: filepath.Join(dir, workerOutput), out: a.out}
	for {
		b, err := os.ReadFile(filepath.Join(dir, workerResult))
		show.more()
		if err == nil && strings.HasSuffix(string(b), "\n") {
			_ = os.RemoveAll(dir)
			code, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				return err
			}
			return exitWith(code)
		}
		if _, err := os.Stat(dir); err != nil {
			return errors.New("the result is gone; see procy service status")
		}
		select {
		case <-ctx.Done():
			a.note("It goes on without this terminal. See %s service status.", a.name)
			return ctx.Err()
		case <-time.After(workerEvery):
		}
	}
}

func (a *app) startWorker(ctx context.Context, s devicesvc.System, dir, exe string, args []string) error {
	var errs []error
	for _, start := range s.Detachers {
		if err := start(ctx, exe, args...); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		for end := time.Now().Add(workerAppear); time.Now().Before(end); time.Sleep(workerEvery) {
			if _, err := os.Stat(filepath.Join(dir, workerStarted)); err == nil {
				return nil
			}
		}
		errs = append(errs, errors.New("it didn't begin"))
	}
	return fmt.Errorf("nothing changed: procy couldn't start itself in the background: %w", errors.Join(errs...))
}

func copyProgram(exe, dir string) (string, error) {
	b, err := os.ReadFile(exe) //nolint:gosec // G304: this program
	if err != nil {
		return "", err
	}
	to := filepath.Join(dir, "procy.exe")
	return to, os.WriteFile(to, b, 0o700) //nolint:gosec // G306: a program
}

// work is the worker. Nothing but its own end stops it.
func (a *app) work(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	if !isAdmin(s) {
		return errUsage
	}
	if err := s.CheckPrivateDir(o.worker); err != nil {
		return err
	}
	ignoreSignals()
	ctx = context.WithoutCancel(ctx)
	out, err := os.OpenFile(filepath.Join(o.worker, workerOutput), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	started, err := os.OpenFile(filepath.Join(o.worker, workerStarted), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = out.Close()
		return err
	}
	_ = started.Close()
	a.out, a.err, a.unseen = out, out, true
	code := a.exitCode(ctx, a.workNow(ctx, s, paths, o))
	_ = out.Close()
	err = os.WriteFile(filepath.Join(o.worker, workerResult), []byte(strconv.Itoa(code)+"\n"), 0o600)
	a.leave(s, paths, o, code == 0)
	return err
}

func (a *app) workNow(ctx context.Context, s devicesvc.System, paths devicesvc.Paths, o *serviceArgs) error {
	m := s.Detect(paths)
	switch o.sub {
	case "restart":
		if err := devicesvc.RestartRunning(ctx, m); err != nil {
			return err
		}
		a.say("The Procy client is running.")
		return nil
	case "stop":
		if err := m.Stop(ctx); err != nil {
			return err
		}
		a.say("The Procy client is stopped.")
		return nil
	case "uninstall":
		return a.uninstallNow(ctx, s, paths, o)
	}
	return errUsage
}

// leave deletes what is left when the other procy has shown the result, or is gone.
func (a *app) leave(s devicesvc.System, paths devicesvc.Paths, o *serviceArgs, done bool) {
	removing := s.GOOS == "windows" && o.sub == "uninstall"
	stay := workerStay
	if removing && done {
		stay *= 4 // another worker, of a restart whose procy is gone, may still run from that folder
	}
	for end := time.Now().Add(stay); time.Now().Before(end); time.Sleep(workerEvery) {
		_, err := os.Stat(filepath.Join(o.worker, workerResult))
		if removing && done {
			// The procy that asked has ended by now, or will soon: then the folder can go, as uninstall.bat wants it.
			_ = os.RemoveAll(s.Path(installFolder(paths)))
			if s.Exists(installFolder(paths)) {
				continue
			}
		}
		if err != nil {
			break
		}
	}
	_ = os.RemoveAll(o.worker)
	if removing { // the program that runs here
		devicesvc.RemoveAtRestart(filepath.Join(o.worker, "procy.exe"), o.worker)
	}
}
