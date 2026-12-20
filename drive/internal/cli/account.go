package cli

import (
	"context"
)

// accountCommands are those about the sign-in and what the server lists.
func (a *app) accountCommands() map[string]func(context.Context, []string) error {
	return map[string]func(context.Context, []string) error{}
}
