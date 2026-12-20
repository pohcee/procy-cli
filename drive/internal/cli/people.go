package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/people"
)

// The commands for people that were Bash once (procy-*.sh). They take their arguments as they are, print what the Bash
// ones printed, and fail with the errors of internal/people. Each file that has some adds its own list here.
func (a *app) peopleCommands() map[string]func(context.Context, []string) error {
	all := map[string]func(context.Context, []string) error{"completion": a.completion}
	for _, some := range []map[string]func(context.Context, []string) error{a.accountCommands(), a.reachCommands()} {
		maps.Copy(all, some)
	}
	return all
}

// login is the sign-in for a command, with the options before it.
func (a *app) signIn(ctx context.Context) (*people.Login, error) {
	return people.Resolve(ctx, a.choice, a.err)
}

// peopleUsage prints a usage, in which $0 is the name of the command: on stdout and status 0 if it was asked for,
// else on w and status 1.
func (a *app) peopleUsage(w io.Writer, command, text string, asked bool) error {
	if asked {
		w = a.out
	}
	if _, err := io.WriteString(w, strings.ReplaceAll(text, "$0", a.usageName(command))); err != nil || asked {
		return err
	}
	return exitWith(1)
}

// printJQ prints JSON as jq does.
func (a *app) printJQ(raw json.RawMessage) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("null")
	}
	out, err := likeJQ(raw)
	if err != nil {
		return people.Failf("The server answered something that isn't JSON.")
	}
	a.say("%s", out)
	return nil
}

// failPrefix is before the message of a people.Fail. Older Windows consoles can't show the sign.
func failPrefix() string {
	if osName() == "windows" {
		return "Error: "
	}
	return "❌ Error: "
}

func (a *app) peopleFail(err error) (status int, ok bool) {
	var f *people.Fail
	if !errors.As(err, &f) {
		return 0, false
	}
	a.note("%s%s", failPrefix(), f.Message)
	return f.Status, true
}
