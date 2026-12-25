//go:build (linux && (amd64 || arm64)) || windows

// Package clouddrive is `procy storage drive`: one cloud drive of a device, a Google Cloud Storage bucket mounted as a
// drive letter or folder. The device's Procy client (rport) starts it and talks to it in JSON lines (the helper
// protocol of share/storage): settings and access tokens come on stdin, the state goes to stdout every 10 seconds and
// when it changes, and the log to stderr.
package clouddrive

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/pohcee/procy-server/share/storage/gcs"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/gcsremote"
	"github.com/pohcee/procy-cli/drive/internal/secret"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// Env is what the helper uses of the system. Tests replace parts of it; the zero value is the real one.
type Env struct {
	// Mount mounts a vfs; default drive.MountAt.
	Mount func(v *vfs.VFS, where string, o drive.MountOptions) (gone <-chan error, unmount func() error, made bool, err error)
	// MayAllowOther tells whether a drive may be for all accounts; default drive.MayAllowOther.
	MayAllowOther func() bool
	// MayBePrivate tells whether a drive may be for this account only; default drive.MayBePrivate.
	MayBePrivate func() bool
	// Client options for the bucket's client, such as Endpoint and HTTP in tests. Bucket and Tokens are set.
	Client gcs.Options
	// DeviceCredentials finds the device's own Google credentials; default gcs.DeviceCredentials.
	DeviceCredentials func(path string) (gcs.TokenSource, error)
	Computer          string        // in the names of conflict copies; default the host name
	StatusEvery       time.Duration // default 10 s
	RetryEvery        time.Duration // a drive that can't be mounted is tried again; default 30 s
	TokenWait         time.Duration // how long a request waits for a token from rport; default 30 s
	EOFDeadline       time.Duration // the uploads that wait when stdin ends without "stop"; default 10 s
	MoveWait          time.Duration // a drive that moves waits this long for its uploads, then tries again; default 30 s
	Log               *slog.Logger
	Quick             bool // tests: short pauses in the cache
}

func (e *Env) defaults() {
	if e.Mount == nil {
		e.Mount = drive.MountAt
	}
	if e.MayAllowOther == nil {
		e.MayAllowOther = drive.MayAllowOther
	}
	if e.MayBePrivate == nil {
		e.MayBePrivate = drive.MayBePrivate
	}
	if e.MoveWait <= 0 {
		e.MoveWait = 30 * time.Second
	}
	if e.DeviceCredentials == nil {
		e.DeviceCredentials = gcs.DeviceCredentials
	}
	if e.Computer == "" {
		e.Computer, _ = os.Hostname()
	}
	if e.StatusEvery <= 0 {
		e.StatusEvery = 10 * time.Second
	}
	if e.RetryEvery <= 0 {
		e.RetryEvery = 30 * time.Second
	}
	if e.TokenWait <= 0 {
		e.TokenWait = 30 * time.Second
	}
	if e.EOFDeadline <= 0 {
		e.EOFDeadline = 10 * time.Second
	}
	if e.Log == nil {
		e.Log = slog.New(slog.DiscardHandler)
	}
}

// Messages of the status.
const (
	msgPrivate = "only visible to the Procy client's account"
	msgShared  = "visible to all accounts of this computer: Windows shows the drives of the Procy client's service to all"
	maxErrors  = 20
)

// Defaults of a drive's settings, for those that are 0.
const (
	defaultCacheMax  = 10 << 10 // MiB (10 GiB)
	defaultCacheFree = 1 << 10  // MiB (1 GiB)
	defaultCacheAge  = 7 * 24   // hours
	defaultSaveAfter = 5        // seconds
	defaultFresh     = 60       // seconds
)

// config is what a config message said.
type config struct {
	drive       storage.Drive
	location    storage.Location
	cacheDir    string
	credentials string
	fed         *fedTokens // where the tokens of its location and access come, from rport
}

// key is what needs another mount when it changes.
func (c *config) key() string {
	b, _ := json.Marshal([]any{
		c.drive.Mount, c.drive.LocationID, c.drive.Prefix, c.drive.ReadOnly, c.drive.AllUsers, c.location.ID,
		c.location.Bucket, c.location.Prefix, c.location.Access, c.cacheDir, c.credentials, // all of tokenFor
	})
	return string(b)
}

// folder is where the drive is in the bucket: the location's folder and the drive's in it.
func (c *config) folder() string {
	p := ""
	for _, part := range []string{c.location.Prefix, c.drive.Prefix} {
		if part != "" && !strings.HasSuffix(part, "/") {
			part += "/" // "team" and "x" are team/x/, not teamx/
		}
		p += part
	}
	return p
}

// tokenFor is the location and access that a fed token is for: another one needs another token.
func (c *config) tokenFor() string {
	b, _ := json.Marshal([]any{c.drive.LocationID, c.location.ID, c.location.Bucket, c.location.Prefix, c.location.Access, c.drive.ReadOnly})
	return string(b)
}

func (c *config) settings() drive.Settings {
	or := func(v, def int) int {
		if v <= 0 {
			return def
		}
		return v
	}
	return drive.Settings{
		MaxSize:   int64(or(c.drive.CacheMaxMB, defaultCacheMax)) << 20,
		MinFree:   int64(or(c.drive.CacheMinFreeMB, defaultCacheFree)) << 20,
		MaxAge:    time.Duration(or(c.drive.CacheAgeH, defaultCacheAge)) * time.Hour,
		SaveAfter: time.Duration(or(c.drive.SaveAfterS, defaultSaveAfter)) * time.Second,
		Fresh:     time.Duration(or(c.drive.FreshS, defaultFresh)) * time.Second,
		ReadOnly:  c.drive.ReadOnly,
	}
}

func checkConfig(m *storage.HelperMessage) (*config, error) {
	switch {
	case m.Drive == nil || m.Location == nil:
		return nil, errors.New("a config without a drive or location")
	case m.Location.Kind != "" && m.Location.Kind != "gcs":
		return nil, fmt.Errorf("storage of the kind %q isn't known to this procy", m.Location.Kind)
	case m.Drive.Mount == "":
		return nil, errors.New("the drive has no place to be mounted at")
	case m.CacheDir == "" || !filepath.IsAbs(m.CacheDir):
		return nil, errors.New("the drive has no folder for its cache")
	case m.Location.Access != storage.AccessKey && m.Location.Access != storage.AccessDevice:
		return nil, fmt.Errorf("access %q isn't known to this procy", m.Location.Access)
	}
	if err := gcs.ValidBucket(m.Location.Bucket); err != nil {
		return nil, err
	}
	c := &config{drive: *m.Drive, location: *m.Location, cacheDir: m.CacheDir, credentials: m.GoogleCredentials}
	if p := c.folder(); strings.HasPrefix(p, "/") || strings.Contains(p, "//") {
		return nil, fmt.Errorf("%q isn't a folder in a bucket", p)
	}
	if runtime.GOOS != "windows" && !filepath.IsAbs(c.drive.Mount) {
		return nil, fmt.Errorf("%s isn't a full path", c.drive.Mount)
	}
	return c, nil
}

// running is a mounted drive.
type running struct {
	cfg      *config
	v        *vfs.VFS
	r        *gcsremote.Remote
	gone     <-chan error
	unmount  func() error
	made     bool
	unlock   func()
	where    string
	stopping bool
	fed      *fedTokens // the tokens of its location, if rport sends them: kept until it is gone
}

// helper is one run of procy storage drive.
type helper struct {
	env Env
	log *slog.Logger

	outMu sync.Mutex
	out   *json.Encoder

	mu        sync.Mutex // the fields below
	tokens    *fedTokens // for the location of the last config read; each location and access has its own
	cfg       *config
	d         *running
	state     string
	message   string
	errs      []storage.PathError
	conflicts int64
	up, down  int64 // of remotes that are gone
	changed   chan struct{}
	sweep     *sweep // the work on the cache folders of the drive's old places
}

// Run is the helper. It ends when stdin says stop, or ends, or ctx does; the drive is unmounted then, after the
// uploads that wait (or the deadline). What isn't uploaded stays in the cache, and is uploaded at the next start; Run
// returns ErrUnsaved then, so that rport keeps the cache (it deletes the cache of a removed drive after exit 0).
func Run(ctx context.Context, in io.Reader, out io.Writer, env Env) error {
	env.defaults()
	h := &helper{
		env: env, log: env.Log, tokens: newFedTokens(env.TokenWait), out: json.NewEncoder(out),
		state: storage.DriveNotMounted, changed: make(chan struct{}, 1),
	}
	msgs := make(chan inMsg)
	go h.read(in, msgs)
	defer h.stopSweep()
	tick := time.NewTicker(env.StatusEvery)
	defer tick.Stop()
	var retryAt time.Time
	report := time.NewTimer(time.Hour)
	report.Stop()
	for {
		var gone <-chan error
		h.mu.Lock()
		if h.d != nil {
			gone = h.d.gone
		}
		h.mu.Unlock()
		select {
		case m, ok := <-msgs:
			if !ok {
				h.log.Info("stdin ended; the drive stops")
				return h.stop(env.EOFDeadline)
			}
			switch m.Type {
			case storage.HelperConfig:
				if h.configure(ctx, &m.HelperMessage, m.fed) != nil {
					retryAt = time.Now().Add(env.RetryEvery)
				}
			case storage.HelperStop:
				deadline := time.Duration(m.DeadlineS) * time.Second
				if deadline <= 0 {
					deadline = 10 * time.Minute
				}
				return h.stop(deadline)
			default:
				h.log.Warn("a message of an unknown type", "type", m.Type)
			}
		case err := <-gone:
			h.log.Warn("the drive was unmounted on this computer", "err", err)
			h.end(fmt.Sprint("unmounted on this computer; it is mounted again in ", env.RetryEvery.Round(time.Second)))
			retryAt = time.Now().Add(env.RetryEvery)
		case <-tick.C:
			h.mu.Lock()
			again := h.d == nil && h.cfg != nil && !retryAt.IsZero() && !time.Now().Before(retryAt)
			move := h.d != nil && h.cfg != nil && h.d.cfg.key() != h.cfg.key() && !time.Now().Before(retryAt)
			cfg := h.cfg
			h.mu.Unlock()
			if move {
				if h.move(ctx, cfg) != nil {
					retryAt = time.Now().Add(env.RetryEvery)
				}
			} else if again {
				if h.start(ctx, cfg) != nil {
					retryAt = time.Now().Add(env.RetryEvery)
				} else {
					retryAt = time.Time{}
				}
			}
			h.send()
		case <-h.changed:
			report.Reset(300 * time.Millisecond) // one line for many changes
		case <-report.C:
			h.send()
		case <-ctx.Done(): // SIGTERM, as when rport ends
			return h.stop(env.EOFDeadline)
		}
	}
}

// inMsg is a message of stdin; a config has the tokens of its location and access with it.
type inMsg struct {
	storage.HelperMessage
	fed *fedTokens
}

// read passes the messages of in, and closes msgs when it ends.
func (h *helper) read(in io.Reader, msgs chan<- inMsg) {
	defer close(msgs)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	holders := map[string]*fedTokens{} // by tokenFor: a drive that goes back to a location gets the tokens sent for it
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m storage.HelperMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			h.log.Warn("a line on stdin isn't a message", "err", err)
			continue
		}
		switch m.Type {
		case storage.HelperToken: // at once, also while a stop or a move waits for uploads that need it
			if m.Token != nil {
				h.mu.Lock()
				f := h.tokens
				h.mu.Unlock()
				f.set(*m.Token)
			}
			continue
		case storage.HelperConfig:
			// A token is for one location and access: the tokens that come after a config are for its location. The
			// config takes the holder of its tokens along, and a drive keeps the one it was mounted with (the old
			// location's, until it moved). This is done here, before the next line is read, so that a token that
			// follows the config is never taken for the old location.
			if c, err := checkConfig(&m); err == nil {
				f := holders[c.tokenFor()]
				if f == nil && len(holders) == 0 {
					h.mu.Lock()
					f = h.tokens // the first location: tokens that came before its config are for it
					h.mu.Unlock()
					holders[c.tokenFor()] = f
				}
				if f == nil {
					f = newFedTokens(h.env.TokenWait)
					holders[c.tokenFor()] = f
				}
				h.mu.Lock()
				h.tokens = f
				h.mu.Unlock()
				msgs <- inMsg{m, f}
				continue
			}
		}
		msgs <- inMsg{HelperMessage: m}
	}
	if err := sc.Err(); err != nil {
		h.log.Warn("stdin", "err", err)
	}
}

// touch says that the status changed.
func (h *helper) touch() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

func (h *helper) set(state, message string) {
	h.mu.Lock()
	changed := h.state != state || h.message != message
	h.state, h.message = state, message
	h.mu.Unlock()
	if changed {
		h.send() // at once: rport and the website show it
	}
}

// addError keeps an error for the status.
func (h *helper) addError(path, message string) {
	h.mu.Lock()
	h.errs = append(h.errs, storage.PathError{Path: path, Message: message})
	if len(h.errs) > maxErrors {
		h.errs = h.errs[len(h.errs)-maxErrors:]
	}
	h.mu.Unlock()
	h.touch()
}

// configure takes new settings: it mounts the drive, or mounts it again elsewhere, or changes what can change.
func (h *helper) configure(ctx context.Context, m *storage.HelperMessage, fed *fedTokens) error {
	c, err := checkConfig(m)
	if err != nil {
		h.log.Error("config", "err", err)
		h.addError("", err.Error())
		h.set(storage.DriveNotMounted, err.Error())
		return err
	}
	c.fed = fed
	h.mu.Lock()
	d := h.d
	h.cfg = c
	h.mu.Unlock()
	if d != nil && d.cfg.key() == c.key() {
		c.settings().Apply(d.v)
		h.mu.Lock()
		d.cfg = c
		h.mu.Unlock()
		h.log.Info("settings changed")
		h.touch()
		return nil
	}
	if d != nil {
		return h.move(ctx, c)
	}
	return h.start(ctx, c)
}

// move mounts a running drive again with new settings. If its place in the bucket changes, the files that wait for
// the old place are uploaded first: the new cache doesn't have them. Until then the drive stays as it was, and move
// is tried again.
func (h *helper) move(ctx context.Context, c *config) error {
	h.mu.Lock()
	d := h.d
	h.mu.Unlock()
	if d == nil {
		return h.start(ctx, c)
	}
	h.log.Info("the drive is mounted again with new settings")
	err := h.flush(d, h.env.MoveWait)
	if err != nil && cacheFolder(d.cfg) != cacheFolder(c) {
		files, bytes := d.v.Cache().Unsaved()
		h.mu.Lock()
		gone := d.fed != nil && d.fed != c.fed && !d.fed.usable() // rport sends no token for the old location
		h.mu.Unlock()
		if !gone {
			h.log.Warn("the drive moves when the files that wait are uploaded to its old place", "files", files, "bytes", bytes, "err", err)
			h.mu.Lock()
			d.stopping = false
			h.mu.Unlock()
			h.set(storage.DriveMounted, fmt.Sprintf("the new settings wait until %d files are uploaded to the old folder", files))
			return err
		}
		// The new settings aren't held back for ever: the files stay in the old place's cache folder, which the
		// status tells of, and are uploaded when the drive is at that location again.
		h.log.Warn("the access to the old location ran out before its files were uploaded; they stay in the cache",
			"files", files, "bytes", bytes, "err", err)
	}
	h.unmountNow(d)
	return h.start(ctx, c)
}

// cacheFolder is the cache's folder for a place in a bucket: the files that wait there are for that place only.
func cacheFolder(c *config) string {
	sum := sha256.Sum256([]byte(c.location.Bucket + "\x00" + c.folder()))
	return filepath.Join(c.cacheDir, hex.EncodeToString(sum[:8]))
}

// start mounts the drive.
func (h *helper) start(ctx context.Context, c *config) (err error) {
	h.set(storage.DriveMounting, "")
	defer func() {
		if err != nil {
			h.log.Error("the drive can't be mounted", "err", err)
			h.addError("", err.Error())
			h.set(storage.DriveNotMounted, err.Error())
		}
	}()
	fed := c.fed
	var tokens gcs.TokenSource = fed
	if c.location.Access == storage.AccessDevice {
		fed = nil
		if tokens, err = h.env.DeviceCredentials(c.credentials); err != nil {
			return fmt.Errorf("the device's Google credentials: %w", err)
		}
	}
	o := h.env.Client
	o.Bucket, o.Tokens = c.location.Bucket, tokens
	if o.UserAgent == "" {
		o.UserAgent = "procy-drive/1"
	}
	client, err := gcs.New(o)
	if err != nil {
		return err
	}
	h.stopSweep() // it may work on the folder of this place
	dir := cacheFolder(c)
	unlock, err := secret.Lock(filepath.Join(c.cacheDir, "lock"), false) // all of it: two helpers never share it
	if err != nil {
		return fmt.Errorf("the folder of the cache: %w", err)
	}
	if unlock == nil {
		return fmt.Errorf("another program uses the cache folder %s", c.cacheDir)
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	if err := writePlace(dir, placeOf(c)); err != nil {
		return fmt.Errorf("the folder of the cache: %w", err)
	}
	r, v, err := h.open(client, c, c.folder(), dir)
	if err != nil {
		return err
	}
	allUsers, message := c.drive.AllUsers, ""
	switch {
	case allUsers && !h.env.MayAllowOther():
		allUsers, message = false, msgPrivate
		h.log.Warn("the drive is only for this account: Linux needs root or user_allow_other in /etc/fuse.conf, Windows the service")
	case !allUsers && !h.env.MayBePrivate():
		message = msgShared
		h.log.Warn(msgShared)
	}
	name := "gcs:" + c.location.Bucket + "/" + strings.TrimSuffix(c.folder(), "/")
	if runtime.GOOS == "windows" {
		name = drive.VolumeName(c.location.Bucket + "-" + strings.TrimSuffix(c.folder(), "/"))
	}
	gone, unmount, made, err := h.env.Mount(v, c.drive.Mount, drive.MountOptions{Name: name, ReadOnly: c.drive.ReadOnly, AllUsers: allUsers})
	if err != nil {
		v.Close()
		return err
	}
	h.log.Info("mounted", "at", c.drive.Mount, "bucket", c.location.Bucket, "folder", c.folder())
	h.mu.Lock()
	h.d = &running{cfg: c, v: v, r: r, gone: gone, unmount: unmount, made: made, unlock: unlock, where: c.drive.Mount, fed: fed}
	h.mu.Unlock()
	h.set(storage.DriveMounted, message)
	h.startSweep(c, client, dir)
	go func() { // a word on access that doesn't work, which would else only be seen when a file is used
		pctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := r.Probe(pctx); err != nil && pctx.Err() == nil {
			h.addError("", "the bucket can't be listed: "+err.Error())
		}
	}()
	return nil
}

// open makes the remote and the vfs of a place in a bucket, whose cache is in dir.
func (h *helper) open(client *gcs.Client, c *config, folder, dir string) (*gcsremote.Remote, *vfs.VFS, error) {
	r, err := gcsremote.New(gcsremote.Options{Client: client, Prefix: folder, CacheDir: dir, Log: h.log})
	if err != nil {
		return nil, nil, err
	}
	vo := c.settings().Options(vfs.Options{
		Cache: cache.Options{
			Dir: filepath.Join(dir, "cache"), Computer: h.env.Computer, TimeStep: time.Second,
			Unsaved: func(int, int64) { h.touch() }, Notice: h.notice,
		},
		FoldLookup: drive.FoldLookup, Log: h.log,
	})
	if h.env.Quick {
		vo.Cache.Patience, vo.Cache.Retry, vo.Patience = 50*time.Millisecond, 50*time.Millisecond, 500*time.Millisecond
	}
	v, err := vfs.New(r, vo)
	if err != nil {
		return nil, nil, fmt.Errorf("the folder of the cache can't be used: %w", err)
	}
	return r, v, nil
}

func (h *helper) notice(n cache.Notice) {
	h.log.Warn("notice", "kind", n.Kind, "path", n.Path, "copy", n.Copy, "err", n.Err)
	switch n.Kind {
	case cache.NoticeConflict, cache.NoticeOther:
		h.mu.Lock()
		h.conflicts++
		h.mu.Unlock()
		h.addError(n.Path, "changed in the bucket and here: the version of this computer is saved as "+n.Copy)
	case cache.NoticeRecovered:
		h.addError(n.Path, "found half written after a crash, and saved")
	default:
		msg := n.Err
		if msg == "" {
			msg = n.Kind
		}
		h.addError(n.Path, msg)
	}
}

// flush waits for the uploads of a drive, at most wait. The drive stays mounted.
func (h *helper) flush(d *running, wait time.Duration) error {
	h.mu.Lock()
	d.stopping = true
	h.mu.Unlock()
	h.set(storage.DriveStopping, "")
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	done := make(chan error, 1)
	go func() { done <- d.v.Cache().Flush(ctx) }()
	tick := time.NewTicker(h.env.StatusEvery)
	var err error
wait:
	for {
		select {
		case err = <-done:
			break wait
		case <-tick.C:
			h.send()
		}
	}
	tick.Stop()
	cancel()
	return err
}

// unmountNow unmounts a drive.
func (h *helper) unmountNow(d *running) {
	if d.unmount != nil {
		if err := d.unmount(); err != nil {
			h.log.Warn("unmount", "err", err)
			drive.ForceUnmount(d.where)
		}
	}
	h.closeDrive(d)
}

// closeDrive forgets a drive that isn't mounted any more.
func (h *helper) closeDrive(d *running) {
	h.stopSweep() // it works while the drive holds the cache's lock
	d.v.Close()
	if d.made {
		_ = os.Remove(d.where) // only if it is empty
	}
	d.unlock()
	up, down := d.r.Transferred()
	h.mu.Lock()
	if h.d == d {
		h.d = nil
	}
	h.up += up
	h.down += down
	h.mu.Unlock()
}

// end notes that the drive was unmounted by somebody else.
func (h *helper) end(message string) {
	h.mu.Lock()
	d := h.d
	h.mu.Unlock()
	if d != nil {
		h.closeDrive(d)
	}
	h.set(storage.DriveNotMounted, message)
}

// ErrUnsaved is Run's answer when files wait in the cache for an upload: it mustn't be deleted.
var ErrUnsaved = errors.New("files that aren't uploaded yet stay in the cache")

// stop ends the helper's work.
func (h *helper) stop(wait time.Duration) error {
	h.mu.Lock()
	d, cfg := h.d, h.cfg
	h.mu.Unlock()
	end := time.AfterFunc(wait, h.cancelSweep) // the old places' uploads have the same time as the drive's
	if d != nil {
		if err := h.flush(d, wait); err != nil {
			files, bytes := d.v.Cache().Unsaved()
			h.log.Warn("files aren't uploaded; they stay on this computer and are uploaded when the drive starts again",
				"files", files, "bytes", bytes)
		}
	}
	h.waitSweep()
	end.Stop()
	if d != nil {
		h.unmountNow(d)
	}
	n := 0
	if cfg != nil {
		n = unsavedIn(cfg.cacheDir)
	}
	if n > 0 {
		h.set(storage.DriveNotMounted, fmt.Sprintf("%d files aren't uploaded yet; they are when the drive starts again", n))
		return fmt.Errorf("%w (%d in %s)", ErrUnsaved, n, cfg.cacheDir)
	}
	h.set(storage.DriveNotMounted, "")
	return nil
}

// unsavedIn counts the files that wait for an upload in the caches of a drive's folder: of its place in the bucket
// now, and of those that it had before.
func unsavedIn(cacheDir string) (n int) {
	dirs, _ := filepath.Glob(filepath.Join(cacheDir, "*", "cache"))
	for _, d := range dirs {
		n += waiting(filepath.Dir(d))
	}
	return n
}

func (h *helper) status() *storage.DriveStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := &storage.DriveStatus{
		State: h.state, Message: h.message, Conflicts: h.conflicts, UploadedB: h.up, DownloadedB: h.down,
		Errors: append([]storage.PathError(nil), h.errs...),
	}
	if h.cfg != nil {
		st.ID = h.cfg.drive.ID
	}
	if sw := h.sweep; sw != nil {
		sw.status(st)
	}
	if d := h.d; d != nil {
		c := d.v.Cache()
		st.CacheBytes = c.Used()
		n, b := c.Unsaved()
		st.UnsavedN, st.UnsavedB = st.UnsavedN+int64(n), st.UnsavedB+b
		up, down := d.r.Transferred()
		st.UploadedB += up
		st.DownloadedB += down
	}
	return st
}

// send writes the status.
func (h *helper) send() {
	m := storage.HelperMessage{Type: storage.HelperStatus, Status: h.status()}
	h.outMu.Lock()
	defer h.outMu.Unlock()
	if err := h.out.Encode(m); err != nil {
		h.log.Warn("stdout", "err", err)
	}
}
