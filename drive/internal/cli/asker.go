package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// terminal asks the person who runs the command.
type terminal struct {
	out  io.Writer
	open func() (in *os.File, done func(), err error)
	// typed: something was asked that isn't saved, so nobody could answer it at the next sign-in to the computer.
	typed bool
	saved string // the account, if its password was saved
	said  string
}

func (t *terminal) print(format string, args ...any) { _, _ = fmt.Fprintf(t.out, format, args...) }

func (t *terminal) Tell(s string) {
	if s != t.said { // it says the same for each way to sign in
		t.said = s
		t.print("%s\n", s)
	}
}

// line reads a line, without showing it if hidden is set.
func (t *terminal) line(ctx context.Context, question string, hidden bool) (string, error) {
	in, done, err := t.open()
	if err != nil {
		t.print("The device asks for something, but there is no terminal to type the answer.\n")
		return "", remote.ErrNobody
	}
	fd := int(in.Fd()) //nolint:gosec // G115: a file descriptor
	before, _ := term.GetState(fd)
	t.print("%s", question)
	type result struct {
		s   string
		err error
	}
	got := make(chan result, 1)
	go func() {
		defer done()
		if hidden {
			b, err := term.ReadPassword(fd)
			got <- result{string(b), err}
			return
		}
		s, err := bufio.NewReaderSize(in, 1).ReadString('\n')
		got <- result{strings.TrimRight(s, "\r\n"), err}
	}()
	select {
	case r := <-got:
		if hidden {
			t.print("\n")
		}
		if r.err != nil {
			return "", remote.ErrNobody
		}
		return r.s, nil
	case <-ctx.Done():
		if before != nil {
			_ = term.Restore(fd, before)
		}
		t.print("\n")
		return "", ctx.Err()
	}
}

func (t *terminal) SignIn(ctx context.Context, q remote.SignIn) (typed remote.Typed, err error) {
	switch q.Reason {
	case remote.AskRefused:
		t.print("The sign-in was refused%s\n", after(q.Said))
	case remote.AskVaultLocked:
		t.print("The vault with the saved sign-in is locked. You can unlock it on the Procy website, or sign in here.\n")
	}
	if q.Notice != "" {
		t.print("%s\n", q.Notice)
	}
	ask := "User: "
	if q.Username != "" {
		ask = fmt.Sprintf("User [%s]: ", q.Username)
	}
	for typed.Username == "" {
		if typed.Username, err = t.line(ctx, ask, false); err != nil {
			return typed, err
		}
		typed.Username = strings.TrimSpace(typed.Username)
		if typed.Username == "" {
			typed.Username = q.Username
		}
	}
	if typed.Password, err = t.line(ctx, "Password: ", true); err != nil {
		return typed, err
	}
	if q.CanSave {
		yes, err := t.line(ctx, "Save it on the Procy server for next time? [y/N] ", false)
		if err != nil {
			return typed, err
		}
		typed.Save = isYes(yes)
	}
	t.typed, t.saved = !typed.Save, ""
	if typed.Save {
		t.saved = typed.Username
	}
	return typed, nil
}

func isYes(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes"
}

func after(said string) string {
	if said == "" {
		return "."
	}
	return ": " + said
}

func (t *terminal) Prompt(ctx context.Context, q remote.Prompt) ([]string, error) {
	t.typed = true
	if q.Wrong || q.Retry {
		t.print("That wasn't right, try again.\n")
	}
	if q.Instruction != "" {
		t.print("%s\n", q.Instruction)
	}
	skip := ""
	if q.CanSkip {
		skip = "(Enter to skip) "
	}
	answers := []string{}
	for _, p := range q.Questions {
		text := strings.TrimRight(p.Text, " ")
		if text == "" {
			text = "Answer:"
		}
		a, err := t.line(ctx, text+" "+skip, !p.Echo)
		if err != nil {
			return nil, err
		}
		answers = append(answers, a)
	}
	if q.CanSkip && strings.Join(answers, "") == "" {
		return nil, nil
	}
	return answers, nil
}

func (t *terminal) HostKey(ctx context.Context, q remote.HostKey) (bool, error) {
	t.print("The device shows another host key than before.\n  before: %s\n  now:    %s\n", q.Old, q.New)
	t.print("That is right if it was set up again. If not, somebody may be in between.\n")
	if !q.CanAccept {
		t.print("You aren't allowed to accept the new one. Ask an administrator of the device in Procy.\n")
		return false, nil
	}
	s, err := t.line(ctx, "Type yes to trust the new key: ", false)
	return strings.EqualFold(strings.TrimSpace(s), "yes"), err
}
