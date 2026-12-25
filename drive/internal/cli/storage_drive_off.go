//go:build !((linux && (amd64 || arm64)) || windows)

package cli

import (
	"context"

	"github.com/pohcee/procy-cli/drive/internal/clouddrive"
	"github.com/pohcee/procy-cli/drive/internal/people"
)

func (a *app) storageDrive(context.Context) error {
	return people.Failf("This procy has no cloud drives: %s.", clouddrive.Why())
}
