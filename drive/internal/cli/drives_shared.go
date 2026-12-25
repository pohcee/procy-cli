//go:build (linux && (amd64 || arm64)) || windows

package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/drive"
)

// sharedState is what GET /shared-storage answers.
type sharedState struct {
	Enabled  bool   `json:"enabled"`
	Name     string `json:"name"`
	MyAccess string `json:"my_access"`
}

// The texts about shared storage that isn't there for the person.
var (
	errSharedOld = errors.New("this Procy server has no shared storage (it needs a newer Procy server)")
	errSharedOff = errors.New("shared storage isn't turned on in this organization. An administrator turns it on on the website: Settings, Cloud storage, Shared storage")
	errSharedNo  = errors.New("you have no access to shared storage: an administrator gives it to user groups on the website (Settings, Cloud storage, Shared storage)")
)

// sharedOf asks the server about shared storage.
func sharedOf(ctx context.Context, s *api.Server) (*sharedState, error) {
	var st sharedState
	err := s.Get(ctx, "/shared-storage", &st)
	var e *api.Error
	switch {
	case errors.As(err, &e) && e.Status == http.StatusNotFound && e.Code == "" && e.Message == "":
		return nil, errSharedOld
	case err != nil:
		return nil, err
	case !st.Enabled:
		return nil, errSharedOff
	case st.MyAccess == "none":
		return nil, errSharedNo
	}
	return &st, nil
}

// sharedSpec asks the server whether the person may mount shared storage, and makes its spec.
func (a *app) sharedSpec(ctx context.Context, o *mountOptions) (*drive.Spec, error) {
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return nil, err
	}
	s, me, err := a.signedIn(ctx, au)
	if err != nil {
		return nil, err
	}
	if _, err := sharedOf(ctx, s); err != nil {
		return nil, err
	}
	spec := &drive.Spec{Auth: *au, User: me, CacheMax: o.cacheSize}
	spec.SetShared()
	spec.Target.ReadOnly = o.readOnly
	spec.Target.Computer, _ = os.Hostname()
	return spec, nil
}

// named is how a drive is called in messages.
func named(spec *drive.Spec) string {
	if spec.Shared() {
		return "Shared storage"
	}
	return spec.Source
}

// driveBase is the folder of the drives' files on this computer.
func driveBase() string {
	base, err := drive.Base()
	if err != nil {
		return "the folder of procy's drives"
	}
	return base
}

// mountList is procy mount without arguments: the drives, and shared storage if it can be mounted and isn't.
func (a *app) mountList(ctx context.Context) error {
	if err := a.mounts(ctx, &params{}); err != nil {
		return err
	}
	all, _ := drive.All()
	for _, k := range all {
		if k.Spec.Shared() && (k.Running || k.Spec.AtLogin) {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return nil //nolint:nilerr // not signed in: only the drives of this computer
	}
	s, err := au.Server(ctx)
	if err != nil {
		return nil //nolint:nilerr // the same
	}
	if st, err := sharedOf(ctx, s); err == nil {
		where := "~/shared"
		if osName() == "windows" {
			where = "S:"
		}
		a.say("\n%s of your organization can be mounted here (beta): procy mount shared %s", sharedName(st), where)
	}
	return nil
}

func sharedName(st *sharedState) string {
	if st.Name == "" || st.Name == "Shared storage" {
		return "Shared storage"
	}
	return "Shared storage \"" + plain(st.Name) + "\""
}
