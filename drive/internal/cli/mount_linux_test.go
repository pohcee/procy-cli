//go:build linux && (amd64 || arm64)

package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

func freePlace(t *testing.T) string { return filepath.Join(t.TempDir(), "drive") }

func addSaves(*computer, map[string]func(name, data string) error) {}

// loginCommand returns what runs at the sign-in to this computer. systemd knows nothing of the folder of a test, so it is
// the other way that is used.
func loginCommand(t *testing.T) []string {
	found, err := filepath.Glob(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "autostart", "*.desktop"))
	require.NoError(t, err)
	if len(found) == 0 {
		return nil
	}
	b, err := os.ReadFile(found[0]) //nolint:gosec // G703: a test
	require.NoError(t, err)
	_, line, _ := strings.Cut(string(b), "\nExec=")
	line, _, _ = strings.Cut(line, "\n")
	return strings.Fields(strings.ReplaceAll(line, `"`, ""))
}

func startLogin(t *testing.T, command []string) {
	require.NoError(t, exec.Command(command[0], command[1:]...).Run()) //nolint:gosec // G204: a test
}

// pty is a terminal with a person who types.
type pty struct {
	master, slave *os.File
	mu            sync.Mutex
	seen          bytes.Buffer
}

func newPTY(t *testing.T) *pty {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip(err)
	}
	fd := int(master.Fd()) //nolint:gosec // G115: a file descriptor
	require.NoError(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0))
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	require.NoError(t, err)
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	require.NoError(t, err)
	p := &pty{master: master, slave: slave}
	go func() { _, _ = io.Copy(p, master) }()
	t.Cleanup(func() { _ = slave.Close(); _ = master.Close() })
	return p
}

func (p *pty) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen.Write(b)
}

func (p *pty) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen.String()
}

// types answers each question once it is on the screen.
func (p *pty) types(t *testing.T, questionsAndAnswers ...string) {
	go func() {
		at := 0
		for i := 0; i < len(questionsAndAnswers); i += 2 {
			for begin := time.Now(); ; time.Sleep(5 * time.Millisecond) {
				if j := strings.Index(p.text()[at:], questionsAndAnswers[i]); j >= 0 {
					at += j + len(questionsAndAnswers[i])
					break
				}
				if time.Since(begin) > 10*time.Second {
					t.Errorf("wasn't asked %q: %s", questionsAndAnswers[i], p.text())
					return
				}
			}
			time.Sleep(30 * time.Millisecond) // until it reads without showing
			_, _ = p.master.WriteString(questionsAndAnswers[i+1] + "\n")
		}
	}()
}

func (p *pty) asker() *terminal {
	return &terminal{out: p.slave, open: func() (*os.File, func(), error) { return p.slave, func() {}, nil }}
}

func TestQuestions(t *testing.T) {
	p := newPTY(t)
	a := p.asker()
	p.types(t, "User [user]: ", `CORP\me`, "Password: ", "hunter2", "next time? [y/N] ", "y")
	typed, err := a.SignIn(t.Context(), remote.SignIn{Username: "user", Reason: remote.AskRefused, Said: "wrong", CanSave: true})
	require.NoError(t, err)
	require.Equal(t, remote.Typed{Username: `CORP\me`, Password: "hunter2", Save: true}, typed)
	require.False(t, a.typed)
	require.Equal(t, `CORP\me`, a.saved)

	p.types(t, "User: ", "", "User: ", "me", "Password: ", "hunter2")
	typed, err = a.SignIn(t.Context(), remote.SignIn{})
	require.NoError(t, err)
	require.Equal(t, remote.Typed{Username: "me", Password: "hunter2"}, typed)
	require.True(t, a.typed)

	p.types(t, "Code: ", "hunter2", "Visible? ", "yes")
	answers, err := a.Prompt(t.Context(), remote.Prompt{Questions: []remote.Question{{Text: "Code: "}, {Text: "Visible?", Echo: true}}})
	require.NoError(t, err)
	require.Equal(t, []string{"hunter2", "yes"}, answers)

	p.types(t, "(Enter to skip) ", "")
	answers, err = a.Prompt(t.Context(), remote.Prompt{CanSkip: true, Questions: []remote.Question{{Text: "Passphrase: "}}})
	require.NoError(t, err)
	require.Nil(t, answers)

	p.types(t, "trust the new key: ", "y")
	yes, err := a.HostKey(t.Context(), remote.HostKey{Old: "SHA256:a", New: "SHA256:b", CanAccept: true})
	require.NoError(t, err)
	require.False(t, yes) // only a whole yes
	require.Contains(t, p.text(), "SHA256:a")
	require.Contains(t, p.text(), "SHA256:b")

	require.NotContains(t, p.text(), "hunter2")
}

func TestRealPassword(t *testing.T) {
	c := withDrives(t)
	c.s.SignIn = func(s *fakeserver.Conn, o fakeserver.Open) error {
		for o.Password != "hunter2" {
			_ = s.JSON(map[string]any{"type": "auth_required", "username": "user", "reason": "none_saved", "can_save": true})
			if err := s.Receive(&o); err != nil {
				return err
			}
		}
		return nil
	}
	p := newPTY(t)
	p.types(t, "User [user]: ", "", "Password: ", "hunter2", "[y/N] ", "n")
	a := &app{name: "procy", out: p.slave, err: p.slave, terminal: p.asker().open}
	err := a.run(t.Context(), []string{"mount", "--at-login", source, c.at})
	require.ErrorContains(t, err, "needs a saved sign-in")
	require.Equal(t, remote.Connected, c.state().Status.State)
	require.NotContains(t, p.text(), "hunter2")
	require.Empty(t, loginCommand(t))
}

// What a program does with an open file that another has replaced or deleted concerns only that file.
func TestRealOldHandles(t *testing.T) {
	c := withDrives(t)
	c.s.Storage.Write("a.txt", "old contents")
	ok(t, "mount", source, c.at)
	f, err := os.OpenFile(c.path("a.txt"), os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close() //nolint:errcheck // a test
	require.Equal(t, "old contents", c.read("a.txt"))
	c.write("new.tmp", "the new contents")
	require.NoError(t, os.Rename(c.path("new.tmp"), c.path("a.txt")))
	require.NoError(t, f.Truncate(3))
	st, err := f.Stat()
	require.NoError(t, err)
	require.Equal(t, int64(3), st.Size())
	require.Equal(t, "the new contents", c.read("a.txt"))

	g, err := os.OpenFile(c.path("a.txt"), os.O_RDWR, 0)
	require.NoError(t, err)
	defer g.Close() //nolint:errcheck // a test
	require.NoError(t, os.Remove(c.path("a.txt")))
	require.NoError(t, g.Truncate(3))
	_, err = g.WriteAt([]byte("x"), 0)
	require.NoError(t, err)
	b := make([]byte, 3)
	_, err = g.ReadAt(b, 0)
	require.NoError(t, err)
	require.Equal(t, "xhe", string(b))
	require.Empty(t, c.names(""))
}

// As the eject button of a file manager does.
func TestRealEject(t *testing.T) {
	c := withDrives(t)
	ok(t, "mount", source, c.at)
	require.Empty(t, c.names("")) // a folder that was never listed can't be used without the device
	c.s.Down(true)
	c.write("a.txt", "one")
	require.NoError(t, exec.Command("fusermount3", "-u", c.at).Run()) //nolint:gosec // G204: a test
	require.Eventually(t, func() bool { st := c.state().Status; return st != nil && st.Ended }, 5*time.Second, 20*time.Millisecond)
	c.s.Down(false)
	require.Contains(t, ok(t, "mount", source, c.at), "is mapped")
	c.has("a.txt", "one")
	require.Equal(t, "one", c.read("a.txt"))
}
