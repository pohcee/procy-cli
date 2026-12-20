package cli

import (
	"context"
)

// reachCommands are those that connect to a device.
func (a *app) reachCommands() map[string]func(context.Context, []string) error {
	return map[string]func(context.Context, []string) error{}
}
