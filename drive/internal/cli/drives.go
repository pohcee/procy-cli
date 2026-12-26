//go:build (linux && (amd64 || arm64)) || windows

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/address"
	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/autostart"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// drivesBuilt: this program has drives.
const drivesBuilt = true

func (a *app) driveCommands() map[string]func(context.Context, *params) error {
	return map[string]func(context.Context, *params) error{"mount": a.mount, "unmount": a.unmount, "umount": a.unmount, "mounts": a.mounts}
}

// hiddenCommand is one that the program starts itself.
func hiddenCommand(name string) bool { return name == drive.Command || name == "__start" }

func (a *app) hidden(ctx context.Context, command string, rest []string) error {
	if command == drive.Command {
		return a.background(ctx, rest)
	}
	if len(rest) != 1 {
		return errUsage
	}
	return drive.Start(rest[0], "", false)
}

// deleteDriveReads deletes what drives only kept to read again.
func deleteDriveReads() { drive.DeleteRead() }

type mountOptions struct {
	source, where     string
	as                string
	readOnly, atLogin bool
	cacheSize         int64 // shared storage: most of the cache of what is only read; 0 is the default
}

func (a *app) parseMount(p *params) (*mountOptions, error) {
	o := &mountOptions{}
	err := p.parse(false, func(name string) (ok bool, err error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--as":
			o.as, err = p.value(name)
			return true, err
		case "--read-only":
			o.readOnly = true
			return true, nil
		case "--at-login":
			o.atLogin = true
			return true, nil
		case "--cache-size":
			v, err := p.value(name)
			if err != nil {
				return true, err
			}
			if o.cacheSize, err = parseSize(v); err != nil || o.cacheSize < 1<<20 {
				return true, fmt.Errorf("--cache-size %s isn't a size of at least 1MB, such as 20GB", v)
			}
			return true, nil
		}
		return a.global(p, name)
	})
	if err != nil {
		return nil, err
	}
	switch len(p.words) {
	case 0: // the list of drives
	case 1:
		o.source = p.words[0]
	case 2:
		o.source, o.where = p.words[0], p.words[1]
	default:
		_ = a.help("mount")
		return nil, errUsage
	}
	return o, nil
}

func (a *app) mount(ctx context.Context, p *params) error {
	o, err := a.parseMount(p)
	if err != nil {
		return err
	}
	if o.source == "" {
		return a.mountList(ctx)
	}
	spec, refusal, err := a.mountSpec(ctx, o)
	if err != nil {
		return err
	}
	key := spec.Key()
	if o.atLogin && (spec.Auth.From == auth.FromCredentials || spec.Auth.From == auth.FromToken) {
		return errors.New("--at-login needs procy login or a profile: PROCY_CREDENTIALS and PROCY_TOKEN aren't there at the next sign-in")
	}
	t := &terminal{out: a.err, open: a.terminal}
	old, err := drive.Load(key)
	if err == nil {
		spec.AtLogin = old.AtLogin
		if spec.CacheMax == 0 {
			spec.CacheMax = old.CacheMax
		}
		if st, err := drive.Ask(key); err == nil {
			if !st.Ended && o.where != "" && !drive.SamePlace(old.Mount, drive.Place(o.where)) {
				return fmt.Errorf("%s is mapped already, at %s. Unmap it there first: procy unmount %s", named(spec), old.Mount, old.Mount)
			}
			if !st.Ended {
				if st.State != remote.Connected {
					if err := drive.Attach(ctx, key, t); err != nil {
						return refusal(err)
					}
				}
				a.say("%s is mapped at %s already.", named(spec), old.Mount)
				return a.atLogin(ctx, o, old, t)
			}
			// What its program is still saving is saved by the new one.
			if err := drive.Unmount(ctx, key, true, func(*drive.Status) {}); err != nil {
				return err
			}
			waitEnd(key)
		}
		if o.where == "" {
			o.where = old.Mount
		}
	}
	if spec.Mount, spec.Made, err = drive.Prepare(o.where); err != nil {
		return err
	}
	if old != nil && old.Made && drive.SamePlace(old.Mount, spec.Mount) {
		spec.Made = true // a crash left it
	}
	err = a.begin(ctx, key, spec, t)
	if err != nil {
		if ctx.Err() != nil && drive.Running(key) {
			quick, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = drive.Unmount(quick, key, true, func(*drive.Status) {})
			cancel()
		}
		waitEnd(key)
		if spec.Made {
			_ = os.Remove(spec.Mount)
		}
		if old != nil {
			_ = old.Save()
		} else {
			_ = drive.Forget(key)
		}
		return refusal(err)
	}
	a.say("%s is mapped at %s.", named(spec), spec.Mount)
	if drive.Elevated() {
		a.say("This prompt runs as an administrator, so Explorer and your other programs don't see the drive. " +
			"For them, unmap it and map it from a normal prompt.")
	}
	if st, err := drive.Ask(key); err == nil {
		switch {
		case st.ReadOnly && !o.readOnly && spec.Shared():
			a.say("It is read-only: your user groups may only read shared storage.")
		case st.ReadOnly && !o.readOnly:
			a.say("It is read-only: this account may not change files there.")
		}
		if spec.Shared() {
			a.say("Shared storage as a drive is in beta. What you change is saved in shared storage a few seconds after you save it.")
		}
		if !st.Encrypted {
			a.say("The file server doesn't encrypt, so others on its network could read what you open.")
		}
		if st.UnsavedFiles > 0 {
			a.say("Not saved last time, so it is now: %s.", files(st.UnsavedFiles))
		}
		a.others(st.Others, spec)
	}
	return a.atLogin(ctx, o, spec, t)
}

// mountSpec asks the server for what a drive needs. refusal says why the server refused it later.
func (a *app) mountSpec(ctx context.Context, o *mountOptions) (spec *drive.Spec, refusal func(error) error, err error) {
	refusal = func(err error) error { return err }
	if isShared(o.source) {
		if o.as != "" {
			return nil, nil, errors.New("--as is for a device's folders; shared storage is reached with your Procy sign-in")
		}
		if spec, err = a.sharedSpec(ctx, o); err != nil {
			return nil, nil, err
		}
		return spec, refusal, drive.CheckSystem()
	}
	if o.cacheSize != 0 {
		return nil, nil, errors.New("--cache-size is for shared storage only (procy mount shared WHERE)")
	}
	src, err := address.Parse(o.source)
	if err != nil {
		return nil, nil, err
	}
	if err := drive.CheckSystem(); err != nil {
		return nil, nil, err
	}
	if spec, err = a.spec(ctx, o, src); err != nil {
		return nil, nil, err
	}
	return spec, func(err error) error { return driveRefusal(err, src.Device, osName()) }, nil
}

// driveRefusal is err, or for a device that refuses connections made by the server ([connections]
// accept_from_server = false) a refusal with exit status 2: the server's message, and where there is SSH, the way that
// works (on Windows nothing may ask for SSH).
func driveRefusal(err error, device, goos string) error {
	var refused *remote.ConnectError
	if !errors.As(err, &refused) || refused.Code != remote.CodeDeviceRefuses && refused.Code != remote.CodeDeviceRefusesServer {
		return err
	}
	message := refused.Error()
	if goos != "windows" {
		message += " Use procy sshfs " + plain(device) + " instead."
	}
	return &connect.Error{Exit: connect.ExitRefused, Code: refused.Code, Message: message}
}

// others tells of files that only another account may save; for shared storage, of files that were left in the place
// where it was before an administrator moved it.
func (a *app) others(all []drive.AccountLeft, spec *drive.Spec) {
	if spec.Shared() {
		for _, o := range all {
			a.say("Not saved before shared storage moved from %s: %s. They stay on this computer, in the drive's folder under %s.",
				remote.Plain(o.Account), files(o.Files), driveBase())
		}
		return
	}
	for _, o := range all {
		account := remote.Plain(o.Account)
		a.say("Changed as %s, and not saved yet: %s. To save that: procy unmount %s, and then: procy mount --as %s %s %s",
			account, files(o.Files), quote(spec.Mount), quote(account), quote(spec.Source), quote(spec.Mount))
	}
}

func (a *app) begin(ctx context.Context, key string, spec *drive.Spec, t *terminal) error {
	if err := spec.Save(); err != nil {
		return err
	}
	if err := drive.Start(key, spec.Auth.Secret, true); err != nil {
		return err
	}
	return drive.Attach(ctx, key, t)
}

func (a *app) atLogin(ctx context.Context, o *mountOptions, spec *drive.Spec, t *terminal) error {
	if !o.atLogin {
		return nil
	}
	if t.typed {
		return errors.New("the drive is mapped, but --at-login needs a saved sign-in, as nobody is asked then. " +
			"Save it when you are asked, or on the page of the device in Procy")
	}
	if t.saved != "" { // the server has to find it without us
		src, err := address.Parse(o.source)
		if err != nil {
			return err
		}
		s, _, err := a.signedIn(ctx, &spec.Auth)
		if err != nil {
			return err
		}
		id, err := savedSignIn(ctx, s, spec.DeviceID, src, t.saved)
		if err != nil {
			return err
		}
		if id != 0 {
			spec.Target.CredentialID, spec.Target.Username = id, ""
		}
	}
	if err := autostart.Enable(spec.Key(), spec.Source); err != nil {
		return fmt.Errorf("the drive is mapped, but can't be at the next sign-in: %w", err)
	}
	spec.AtLogin = true
	if err := spec.Save(); err != nil {
		return err
	}
	a.say("It will be mapped again at each sign-in. To end that: procy unmount --forget %s", spec.Mount)
	return nil
}

// spec asks the server for all that a drive needs.
func (a *app) spec(ctx context.Context, o *mountOptions, src *address.Source) (*drive.Spec, error) {
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return nil, err
	}
	s, me, err := a.signedIn(ctx, au)
	if err != nil {
		return nil, err
	}
	if err := s.CheckDrives(ctx); err != nil {
		return nil, err
	}
	device, err := connect.FindDevice(ctx, au, s, src.Device)
	if err != nil {
		return nil, err
	}
	spec := &drive.Spec{Auth: *au, User: me, DeviceID: device.ID, As: o.as}
	spec.SetSource(src)
	spec.Target.ReadOnly = o.readOnly
	spec.Target.Computer, _ = os.Hostname()
	if o.as != "" {
		spec.Target.Username = o.as
		if spec.Target.CredentialID, err = savedSignIn(ctx, s, device.ID, src, o.as); err != nil {
			return nil, err
		}
		if spec.Target.CredentialID != 0 {
			spec.Target.Username = ""
		}
	}
	return spec, nil
}

// savedSignIn returns the id of the saved sign-in of an account, or 0: then the person is asked for the password.
func savedSignIn(ctx context.Context, s *api.Server, device string, src *address.Source, as string) (int64, error) {
	all, err := s.Credentials(ctx, device)
	if status := api.Status(err); status == 403 || status == 404 {
		return 0, nil // it may not see them
	}
	if err != nil {
		return 0, err
	}
	best, points := int64(0), 0
	for i := range all {
		c := &all[i]
		if !strings.EqualFold(c.Account(), as) && (c.Domain == "" || !strings.EqualFold(c.Username, as)) {
			continue
		}
		p := 1
		host, port := c.Settings.Host, c.Settings.Port
		if address.OnDevice(host) {
			host = ""
		}
		switch {
		case src.Kind == remote.KindSFTP && c.Type == "ssh":
		case src.Kind == remote.KindSMB && c.Type == "smb" && strings.EqualFold(host, src.Host) && (port == src.Port || port == 445 && src.Port == 0):
			if p += 4; strings.EqualFold(c.Settings.Share, src.Share) {
				p += 4
			}
		case src.Kind == remote.KindSMB && c.Type == "rdp" && src.Host == "" && host == "": // the account is the same
		default:
			continue
		}
		if c.Default {
			p += 2
		}
		if strings.EqualFold(c.Account(), as) {
			p++
		}
		if p > points {
			best, points = c.ID, p
		}
	}
	return best, nil
}

func (a *app) unmount(ctx context.Context, p *params) error {
	var now, forget, every bool
	if err := a.options(p, map[string]*bool{"--now": &now, "--forget": &forget, "--all": &every}); err != nil {
		return err
	}
	if every == (len(p.words) == 1) || len(p.words) > 1 {
		_ = a.help("unmount")
		return errUsage
	}
	all, err := drive.All()
	if err != nil {
		return err
	}
	var chosen []drive.Known
	for _, k := range all {
		if every && (k.Running || forget || drive.Dead(k.Spec)) || !every && matches(&k, p.words[0]) {
			chosen = append(chosen, k)
		}
	}
	if len(chosen) == 0 {
		if every {
			a.say("No drives are mapped.")
			return nil
		}
		return fmt.Errorf("nothing is mapped at %s (see procy mounts)", p.words[0])
	}
	if !every && len(chosen) > 1 {
		// One place may have had several drives, one after the other.
		for _, k := range chosen {
			if k.Running {
				chosen = []drive.Known{k}
				break
			}
		}
		if len(chosen) > 1 {
			return fmt.Errorf("several drives were mapped at %s. Say which: DEVICE:FOLDER, as procy mounts shows it", p.words[0])
		}
	}
	var failed []error
	for _, k := range chosen {
		if err := a.unmountOne(ctx, &k, now, forget); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", k.Spec.Mount, err))
		}
	}
	return errors.Join(failed...)
}

func matches(k *drive.Known, typed string) bool {
	if isShared(typed) && k.Spec.Shared() {
		return true
	}
	if src, err := address.Parse(typed); err == nil && len(src.Device) > 1 && src.String() == k.Spec.Source {
		return true
	}
	return drive.SamePlace(k.Spec.Mount, drive.Place(typed))
}

func (a *app) unmountOne(ctx context.Context, k *drive.Known, now, forget bool) error {
	if !k.Running && drive.CleanUp(k.Spec) {
		a.say("%s is unmapped. The program of the drive had ended unexpectedly.", k.Spec.Mount)
		if !forget {
			a.stays(k.Key)
			return nil
		}
	}
	if !k.Running && !forget {
		if k.Left > 0 {
			return fmt.Errorf("it isn't mapped now; %d files are kept until it is mapped again", k.Left)
		}
		return errors.New("it isn't mapped now")
	}
	if k.Running {
		last := -1
		err := drive.Unmount(ctx, k.Key, now, func(st *drive.Status) {
			if st.UnsavedFiles > 0 && st.UnsavedFiles != last {
				last = st.UnsavedFiles
				a.note("%s", waitingFor(st))
			}
		})
		if ctx.Err() != nil {
			a.note("It stays mapped. To unmap it at once: procy unmount --now %s", k.Spec.Mount)
		}
		if errors.Is(err, drive.ErrNoAnswer) {
			return fmt.Errorf("%w for long. It may still end by itself: see procy mounts", err)
		}
		if err != nil {
			return err
		}
		waitEnd(k.Key)
		a.say("%s is unmapped.", k.Spec.Mount)
	}
	if forget {
		if k.Spec.AtLogin {
			if err := autostart.Disable(k.Key); err != nil {
				return err
			}
			k.Spec.AtLogin = false
			if err := k.Spec.Save(); err != nil {
				return err
			}
		}
		return drive.Forget(k.Key)
	}
	a.stays(k.Key)
	if k.Spec.AtLogin {
		a.say("It is mapped again at the next sign-in. To end that: procy unmount --forget %s", k.Spec.Mount)
	}
	return nil
}

func (a *app) stays(key string) {
	if n := drive.Left(key); n > 0 {
		a.say("Not saved on the device yet: %s. What isn't saved stays on this computer until the drive is mapped again.", files(n))
	}
}

func waitingFor(st *drive.Status) string {
	text := fmt.Sprintf("Saving %s (%s)…", files(st.UnsavedFiles), size(st.UnsavedBytes))
	if st.State != remote.Connected {
		text = fmt.Sprintf("%s can't be saved now: the drive isn't connected. Waiting…", files(st.UnsavedFiles))
	} else if len(st.Pending) > 0 && st.Pending[0].Err != "" {
		text += "\n  " + remote.Plain(st.Pending[0].Path+": "+st.Pending[0].Err)
	}
	return text
}

func waitEnd(key string) {
	for begin := time.Now(); time.Since(begin) < 15*time.Second && drive.Running(key); {
		time.Sleep(50 * time.Millisecond)
	}
}

func files(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func size(n int64) string {
	units := []string{"bytes", "KB", "MB", "GB", "TB"}
	x, i := float64(n), 0
	for x >= 1024 && i < len(units)-1 {
		x /= 1024
		i++
	}
	if i == 0 || x >= 10 {
		return fmt.Sprintf("%.0f %s", x, units[i])
	}
	return fmt.Sprintf("%.1f %s", x, units[i])
}

func (a *app) mounts(_ context.Context, p *params) error {
	var asJSON bool
	if err := a.options(p, map[string]*bool{"--json": &asJSON}); err != nil {
		return err
	}
	if len(p.words) > 0 {
		_ = a.help("mounts")
		return errUsage
	}
	all, err := drive.All()
	if err != nil {
		return err
	}
	shown := all[:0]
	for _, k := range all {
		if k.Running || k.Left > 0 || k.Spec.AtLogin || drive.Dead(k.Spec) || drive.EndedLately(&k) {
			shown = append(shown, k)
		}
	}
	if asJSON {
		return a.mountsJSON(shown)
	}
	if len(shown) == 0 {
		a.say("No drives are mapped.")
		return nil
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 3, ' ', 0)
	_, _ = fmt.Fprintln(w, "DRIVE\tFROM\tSTATE\tNOT SAVED YET")
	for _, k := range shown {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", k.Spec.Mount, k.Spec.Source, stateOf(&k), unsaved(&k))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for i := range shown {
		a.mountDetails(&shown[i])
	}
	return nil
}

// mountDetails says what there is to know about a drive of procy mounts, below the table.
func (a *app) mountDetails(k *drive.Known) {
	if k.Status != nil && k.Status.Error != "" {
		a.say("\n%s: %s", k.Spec.Mount, remote.Plain(k.Status.Error))
		if k.Status.State == remote.Stopped {
			a.say("To connect it: procy mount %s %s", quote(k.Spec.Source), quote(k.Spec.Mount))
		}
	}
	if k.Status != nil && k.Status.Note != "" {
		a.say("\n%s: %s", k.Spec.Mount, remote.Plain(k.Status.Note))
	}
	a.others(k.Others, k.Spec)
	for _, n := range k.Notices {
		if time.Since(n.At) < 7*24*time.Hour {
			a.say("\n%s, %s: %s", k.Spec.Mount, n.At.Local().Format("2006-01-02 15:04"), drive.Explain(n))
		}
	}
}

func (a *app) mountsJSON(all []drive.Known) error {
	type entry struct {
		Mount   string `json:"mount"`
		Source  string `json:"source"`
		Device  string `json:"device_id"`
		AtLogin bool   `json:"at_login"`
		drive.Known
	}
	list := []entry{}
	for _, k := range all {
		list = append(list, entry{k.Spec.Mount, k.Spec.Source, k.Spec.DeviceID, k.Spec.AtLogin, k})
	}
	e := json.NewEncoder(a.out)
	e.SetIndent("", "  ")
	return e.Encode(list)
}

func stateOf(k *drive.Known) string {
	switch {
	case !k.Running && drive.Dead(k.Spec):
		return "ended unexpectedly, unmount it"
	case !k.Running:
		return "not mapped"
	case k.Status == nil:
		return "doesn't answer"
	case k.Status.Ended:
		return "unmapped, still saving"
	}
	s := map[remote.Phase]string{
		remote.Connected: "connected", remote.Connecting: "connecting", remote.Waiting: "not connected", remote.Stopped: "needs you",
	}[k.Status.State]
	if k.Status.ReadOnly || k.Spec.Target.ReadOnly {
		s += ", read-only"
	}
	return s
}

func unsaved(k *drive.Known) string {
	if k.Left == 0 {
		return "-"
	}
	if k.Status != nil {
		return fmt.Sprintf("%s (%s)", files(k.Left), size(k.Status.UnsavedBytes))
	}
	return files(k.Left)
}

// quote writes a word for the shells of the system.
func quote(s string) string {
	if runtime.GOOS == "windows" {
		if strings.ContainsAny(s, " &()'%^,;$") {
			return `"` + s + `"`
		}
		return s
	}
	if s != "" && !strings.ContainsAny(s, " \t\\'\"$&()<>|;*?`!#~[]{}") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// background is the program of one drive.
func (a *app) background(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	o := drive.RunOptions{App: "procy-drive/" + Version, Attended: len(args) > 1 && args[1] == "attended"}
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeNamedPipe != 0 {
		o.Secret = drive.ReadSecret(os.Stdin)
	}
	log, err := drive.OpenLog(args[0])
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	o.Log = log
	o.Quick = os.Getenv("PROCY_TEST_QUICK") != ""
	err = drive.Run(ctx, args[0], o)
	if errors.Is(err, drive.ErrMounted) && !o.Attended {
		return nil // else systemd would try until the person unmounts it, and mount it again then
	}
	return err
}
