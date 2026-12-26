//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/pohcee/procy-server/share/storage/gcs"
	"github.com/pohcee/procy-server/share/storage/gcs/gcstest"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/drive"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// fakeMount stands for FUSE or WinFsp: it keeps the vfs that would be mounted.
type fakeMount struct {
	mu      sync.Mutex
	v       *vfs.VFS
	where   string
	o       drive.MountOptions
	mounts  int
	gone    chan error
	refuse  error
	unmount int
}

func (m *fakeMount) mount(v *vfs.VFS, where string, o drive.MountOptions) (<-chan error, func() error, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse != nil {
		return nil, nil, false, m.refuse
	}
	m.v, m.where, m.o, m.gone = v, where, o, make(chan error, 1)
	m.mounts++
	return m.gone, func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.unmount++
		return nil
	}, false, nil
}

// state returns how many mounts and unmounts there were, and the last place and options.
func (m *fakeMount) state() (mounts, unmounts int, where string, o drive.MountOptions) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounts, m.unmount, m.where, m.o
}

func (m *fakeMount) vfs() *vfs.VFS {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.v
}

type run struct {
	t      *testing.T
	f      *gcstest.Fake
	m      *fakeMount
	in     *io.PipeWriter
	status chan storage.DriveStatus
	done   chan error
	cache  string
}

func start(t *testing.T, change func(*Env)) *run {
	f := gcstest.New(t)
	f.UseForAuth(t) // the device's own access: the fake's metadata server, never the machine's (a CI runner has one)
	r := &run{t: t, f: f, m: &fakeMount{}, status: make(chan storage.DriveStatus, 1000), done: make(chan error, 1), cache: t.TempDir()}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r.in = inW
	env := Env{
		Mount: r.m.mount, MayAllowOther: func() bool { return true }, Client: f.Options(), Computer: "pc",
		StatusEvery: 50 * time.Millisecond, RetryEvery: 100 * time.Millisecond, TokenWait: 2 * time.Second, Quick: true,
		// not this computer's gcloud or key files
		DeviceCredentials: func(string) (gcs.TokenSource, error) { return gcs.MetadataToken(), nil },
	}
	if change != nil {
		change(&env)
	}
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m storage.HelperMessage
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.Type == storage.HelperStatus && m.Status != nil {
				select {
				case r.status <- *m.Status:
				default: // nobody waits for statuses: the helper mustn't stop at its next line
				}
			}
		}
	}()
	go func() { r.done <- Run(context.Background(), inR, outW, env); _ = outW.Close() }()
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-r.done:
		case <-time.After(20 * time.Second):
			t.Errorf("the helper didn't end; its goroutines:\n%s", dump(t))
		}
	})
	return r
}

func (r *run) send(m storage.HelperMessage) {
	r.t.Helper()
	b, _ := json.Marshal(m)
	_, err := r.in.Write(append(b, '\n'))
	require.NoError(r.t, err)
}

func (r *run) config(d storage.Drive, access string) {
	r.send(storage.HelperMessage{
		Type: storage.HelperConfig, Drive: &d, CacheDir: r.cache,
		Location: &storage.Location{ID: "l1", Kind: "gcs", Bucket: r.f.Bucket, Prefix: "procy/", Access: access},
	})
}

// until waits for a status that ok likes.
func (r *run) until(what string, ok func(storage.DriveStatus) bool) storage.DriveStatus {
	r.t.Helper()
	limit := time.After(15 * time.Second)
	var last storage.DriveStatus
	for {
		select {
		case s := <-r.status:
			if last = s; ok(s) {
				return s
			}
		case <-limit:
			r.t.Fatalf("never %s; last %+v", what, last)
		}
	}
}

func mounted(s storage.DriveStatus) bool { return s.State == storage.DriveMounted }

func write(t *testing.T, v *vfs.VFS, name, data string) {
	t.Helper()
	h, err := v.Root().Create(t.Context(), name, vfs.Mode{Cut: true})
	require.NoError(t, err)
	_, err = h.WriteAt(t.Context(), []byte(data), 0)
	require.NoError(t, err)
	h.Close()
}

func TestConfigTokenStatusStop(t *testing.T) {
	r := start(t, nil)
	r.f.RequireToken("t1", "t2")
	r.config(storage.Drive{ID: "d1", Mount: filepath.Join(t.TempDir(), "x"), Prefix: "drive/", SaveAfterS: 1}, storage.AccessKey)
	s := r.until("mounted", mounted)
	require.Equal(t, "d1", s.ID)
	require.Empty(t, s.Message)
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t1", Expires: time.Now().Add(time.Hour)}})

	write(t, r.m.vfs(), "report.txt", "numbers")
	r.until("the file waits", func(s storage.DriveStatus) bool { return s.UnsavedN == 1 })
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 7 })
	data, o, ok := r.f.Object("procy/drive/report.txt")
	require.True(t, ok)
	require.Equal(t, "numbers", string(data))
	require.NotEmpty(t, o.Metadata[gcs.MTimeKey])

	// An expired token isn't used: the next one is waited for.
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "old", Expires: time.Now().Add(-time.Minute)}})
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t2", Expires: time.Now().Add(time.Hour)}})
	write(t, r.m.vfs(), "second.txt", "more")

	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 10})
	select {
	case err := <-r.done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't stop")
	}
	r.done <- nil // for the cleanup
	_, _, ok = r.f.Object("procy/drive/second.txt")
	require.True(t, ok, "stop waits for the uploads")
	_, unmounts, _, _ := r.m.state()
	require.Equal(t, 1, unmounts)
	r.until("not mounted at the end", func(s storage.DriveStatus) bool { return s.State == storage.DriveNotMounted })
}

func TestRefusedTokenLosesNothing(t *testing.T) {
	r := start(t, nil)
	r.f.RequireToken("t1")
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, storage.AccessKey)
	r.until("mounted", mounted)
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t1", Expires: time.Now().Add(time.Hour)}})
	write(t, r.m.vfs(), "f", "data")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })

	r.f.RequireToken("t2") // t1 was revoked
	write(t, r.m.vfs(), "g", "more")
	time.Sleep(500 * time.Millisecond)
	_, _, ok := r.f.Object("procy/g")
	require.False(t, ok, "not with a refused token")
	r.until("it waits", func(s storage.DriveStatus) bool { return s.UnsavedN == 1 })
	r.send(storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: "t2", Expires: time.Now().Add(time.Hour)}})
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 8 })
}

func TestDeviceCredentials(t *testing.T) {
	var asked string
	r := start(t, func(e *Env) {
		e.DeviceCredentials = func(path string) (gcs.TokenSource, error) { asked = path; return gcs.StaticToken("dev"), nil }
	})
	r.f.RequireToken("dev")
	r.send(storage.HelperMessage{
		Type: storage.HelperConfig, Drive: &storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, CacheDir: r.cache,
		GoogleCredentials: "/etc/procy/key.json",
		Location:          &storage.Location{ID: "l1", Bucket: r.f.Bucket, Access: storage.AccessDevice},
	})
	r.until("mounted", mounted)
	require.Equal(t, "/etc/procy/key.json", asked)
	write(t, r.m.vfs(), "f", "data")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UploadedB == 4 && s.UnsavedN == 0 })
}

func TestChangesLiveOrMountAgain(t *testing.T) {
	r := start(t, nil)
	d := storage.Drive{ID: "d1", Mount: "/mnt/a", SaveAfterS: 1}
	r.config(d, storage.AccessDevice)
	r.until("mounted", mounted)
	v := r.m.vfs()
	d.FreshS, d.CacheMaxMB = 5, 100
	r.config(d, storage.AccessDevice)
	time.Sleep(200 * time.Millisecond)
	mounts, _, _, _ := r.m.state()
	require.Equal(t, 1, mounts, "settings that can change, change live")
	require.Same(t, v, r.m.vfs())
	require.Equal(t, int64(100)<<20, v.Cache().Limits().MaxSize)

	d.Mount = "/mnt/b"
	r.config(d, storage.AccessDevice)
	r.until("mounted again", func(s storage.DriveStatus) bool { n, _, _, _ := r.m.state(); return mounted(s) && n == 2 })
	_, unmounts, where, _ := r.m.state()
	require.Equal(t, "/mnt/b", where)
	require.Equal(t, 1, unmounts)
}

func TestOnlyForTheClientsAccount(t *testing.T) {
	r := start(t, func(e *Env) { e.MayAllowOther = func() bool { return false } })
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", AllUsers: true}, storage.AccessDevice)
	s := r.until("mounted", mounted)
	require.Equal(t, msgPrivate, s.Message)
	_, _, _, o := r.m.state()
	require.False(t, o.AllUsers)
}

func TestMountFailsThenWorks(t *testing.T) {
	r := start(t, nil)
	r.m.refuse = errors.New("Z: is in use already")
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x"}, storage.AccessDevice)
	s := r.until("not mounted", func(s storage.DriveStatus) bool { return s.State == storage.DriveNotMounted && s.Message != "" })
	require.Contains(t, s.Message, "in use")
	r.m.mu.Lock()
	r.m.refuse = nil
	r.m.mu.Unlock()
	r.until("mounted on a later try", mounted)

	r.m.mu.Lock()
	gone := r.m.gone
	r.m.mu.Unlock()
	gone <- errors.New("fusermount -u")
	r.until("unmounted by somebody", func(s storage.DriveStatus) bool { return s.State == storage.DriveNotMounted })
	r.until("mounted again", mounted)
}

func TestBadConfig(t *testing.T) {
	r := start(t, nil)
	r.send(storage.HelperMessage{Type: storage.HelperConfig, Drive: &storage.Drive{ID: "d1", Mount: "/mnt/x"}, CacheDir: r.cache,
		Location: &storage.Location{Bucket: "No", Access: storage.AccessKey}})
	s := r.until("refused", func(s storage.DriveStatus) bool { return s.Message != "" })
	require.Equal(t, storage.DriveNotMounted, s.State)
	mounts, _, _, _ := r.m.state()
	require.Zero(t, mounts)
}

func TestEndOfInput(t *testing.T) {
	r := start(t, nil)
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 60}, storage.AccessDevice)
	r.until("mounted", mounted)
	write(t, r.m.vfs(), "f", "data")
	require.NoError(t, r.in.Close())
	select {
	case err := <-r.done:
		require.NoError(t, err)
		r.done <- nil
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't end")
	}
	_, _, ok := r.f.Object("procy/f")
	require.True(t, ok, "what waited was uploaded before the end")
}

func TestFeatures(t *testing.T) {
	was := checkSystem
	t.Cleanup(func() { checkSystem = was })
	checkSystem = func() error { return nil }
	require.Equal(t, []string{"drive"}, Features())
	checkSystem = func() error { return errors.New("no FUSE") }
	require.Equal(t, []string{}, Features())
	require.Equal(t, "no FUSE", Why())
}

func token(s string) storage.HelperMessage {
	return storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: s, Expires: time.Now().Add(time.Hour)}}
}

// A token that comes while the drive stops is used for the uploads that the stop waits for.
func TestTokenDuringStop(t *testing.T) {
	r := start(t, func(e *Env) { e.TokenWait = 200 * time.Millisecond })
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, storage.AccessKey)
	r.until("mounted", mounted)
	r.send(token("t0"))
	write(t, r.m.vfs(), "f", "data")
	r.f.RequireToken("t1") // t0 is refused now
	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 30})
	time.Sleep(500 * time.Millisecond)
	r.send(token("t1"))
	select {
	case err := <-r.done:
		require.NoError(t, err)
		r.done <- nil
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't stop when the upload could be done")
	}
	_, _, ok := r.f.Object("procy/f")
	require.True(t, ok)
}

// sawTokens notes the tokens of the requests.
type sawTokens struct {
	mu   sync.Mutex
	seen []string
	urls []string
}

func (s *sawTokens) RoundTrip(rq *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.seen = append(s.seen, strings.TrimPrefix(rq.Header.Get("Authorization"), "Bearer "))
	s.urls = append(s.urls, rq.URL.String())
	s.mu.Unlock()
	return http.DefaultTransport.RoundTrip(rq)
}

// sentFor returns the tokens of the requests since n whose address has part in it.
func (s *sawTokens) sentFor(n int, part string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i := n; i < len(s.seen); i++ {
		if strings.Contains(s.urls[i], part) {
			out = append(out, s.seen[i])
		}
	}
	return out
}

func (s *sawTokens) since(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen[n:])
}

func (s *sawTokens) n() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// The token of a location isn't used for another one: Google would refuse it, and the drive would say it is denied.
func TestNewLocationWaitsForItsToken(t *testing.T) {
	saw := &sawTokens{}
	r := start(t, func(e *Env) { e.Client.HTTP = &http.Client{Transport: saw} })
	d := storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}
	r.config(d, storage.AccessKey)
	r.until("mounted", mounted)
	r.send(token("for-l1"))
	write(t, r.m.vfs(), "f", "data")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })

	from := saw.n()
	r.send(storage.HelperMessage{
		Type: storage.HelperConfig, Drive: &d, CacheDir: r.cache,
		Location: &storage.Location{ID: "l2", Kind: "gcs", Bucket: r.f.Bucket, Prefix: "other/", Access: storage.AccessKey},
	})
	r.until("mounted again", func(s storage.DriveStatus) bool { n, _, _, _ := r.m.state(); return mounted(s) && n == 2 })
	time.Sleep(300 * time.Millisecond) // the drive tries the bucket when it is mounted
	r.send(token("for-l2"))
	write(t, r.m.vfs(), "g", "more")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 8 })
	require.NotContains(t, saw.since(from), "for-l1")
	_, _, ok := r.f.Object("other/g")
	require.True(t, ok)
}

// A drive that moves to another folder uploads what waits for the old one first: else it would stay behind.
func TestMoveWaitsForTheUploads(t *testing.T) {
	r := start(t, func(e *Env) { e.TokenWait = 100 * time.Millisecond; e.MoveWait = 200 * time.Millisecond })
	d := storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}
	r.config(d, storage.AccessKey)
	r.until("mounted", mounted)
	r.send(token("t0"))
	write(t, r.m.vfs(), "f", "data")
	r.f.RequireToken("t1") // t0 is refused now

	d.Prefix = "moved/"
	r.config(d, storage.AccessKey)
	s := r.until("it waits", func(s storage.DriveStatus) bool { return mounted(s) && s.Message != "" })
	require.Contains(t, s.Message, "upload")
	time.Sleep(500 * time.Millisecond)
	mounts, _, _, _ := r.m.state()
	require.Equal(t, 1, mounts, "not moved while files wait")

	r.send(token("t1"))
	r.until("moved", func(s storage.DriveStatus) bool {
		n, _, _, _ := r.m.state()
		return mounted(s) && n == 2 && s.Message == ""
	})
	_, _, ok := r.f.Object("procy/f")
	require.True(t, ok, "the file went to the old folder")
}

// On Windows the drives of the Procy client's service are seen by all accounts: the status says so.
func TestCantBePrivate(t *testing.T) {
	r := start(t, func(e *Env) { e.MayBePrivate = func() bool { return false } })
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x"}, storage.AccessDevice)
	s := r.until("mounted", mounted)
	require.Equal(t, msgShared, s.Message)
}

func TestFolder(t *testing.T) {
	for _, c := range []struct{ location, drive, want string }{
		{"", "", ""}, {"team", "", "team/"}, {"team/", "x", "team/x/"}, {"team", "x/", "team/x/"}, {"", "x/y", "x/y/"},
	} {
		cfg := &config{location: storage.Location{Prefix: c.location}, drive: storage.Drive{Prefix: c.drive}}
		require.Equal(t, c.want, cfg.folder(), "%+v", c)
	}
}

// A stop before the uploads are done ends with an error: rport keeps the cache then.
func TestStopWithFilesThatWait(t *testing.T) {
	r := start(t, func(e *Env) { e.TokenWait = 100 * time.Millisecond })
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, storage.AccessKey)
	r.until("mounted", mounted)
	r.send(token("t0"))
	write(t, r.m.vfs(), "f", "data")
	r.f.RequireToken("t1") // t0 is refused now
	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 1})
	select {
	case err := <-r.done:
		require.ErrorIs(t, err, ErrUnsaved)
		r.done <- nil
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't stop")
	}
	// The next helper finds the file, and uploads it.
	r2 := start(t, func(e *Env) { e.Client.Endpoint = r.f.URL })
	r2.f = r.f
	r2.cache = r.cache
	r2.config(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, storage.AccessKey)
	r2.until("mounted", mounted)
	r2.send(token("t1"))
	r2.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })
	r2.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: 5})
	select {
	case err := <-r2.done:
		require.NoError(t, err)
		r2.done <- nil
	case <-time.After(15 * time.Second):
		t.Fatal("it didn't stop")
	}
}

// Two helpers never share a cache folder.
func TestOneHelperPerCacheFolder(t *testing.T) {
	r := start(t, nil)
	r.config(storage.Drive{ID: "d1", Mount: "/mnt/x"}, storage.AccessDevice)
	r.until("mounted", mounted)
	r2 := start(t, func(e *Env) { e.Client.Endpoint = r.f.URL })
	r2.f, r2.cache = r.f, r.cache
	r2.config(storage.Drive{ID: "d1", Mount: "/mnt/y", Prefix: "other/"}, storage.AccessDevice)
	s := r2.until("refused", func(s storage.DriveStatus) bool { return s.State == storage.DriveNotMounted && s.Message != "" })
	require.Contains(t, s.Message, "another program uses the cache folder")
}

func (r *run) configAt(d storage.Drive, l storage.Location) {
	r.send(storage.HelperMessage{Type: storage.HelperConfig, Drive: &d, CacheDir: r.cache, Location: &l})
}

func (r *run) stopped(deadline int) error {
	r.t.Helper()
	r.send(storage.HelperMessage{Type: storage.HelperStop, DeadlineS: deadline})
	select {
	case err := <-r.done:
		r.done <- nil // for the cleanup
		return err
	case <-time.After(20 * time.Second):
		r.t.Fatal("it didn't stop")
		return nil
	}
}

func tokenUntil(s string, at time.Time) storage.HelperMessage {
	return storage.HelperMessage{Type: storage.HelperToken, Token: &storage.Token{AccessToken: s, Expires: at}}
}

var (
	l1 = storage.Location{ID: "l1", Kind: "gcs", Prefix: "procy/", Access: storage.AccessKey}
	l2 = storage.Location{ID: "l2", Kind: "gcs", Prefix: "other/", Access: storage.AccessKey}
)

func at(l storage.Location, bucket string) storage.Location { l.Bucket = bucket; return l }

// A token that comes right after the config of a new location is for it: the messages count in their order.
func TestTokenRightAfterANewLocation(t *testing.T) {
	saw := &sawTokens{}
	r := start(t, func(e *Env) { e.Client.HTTP = &http.Client{Transport: saw}; e.TokenWait = 5 * time.Second })
	d := storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}
	for range 5 {
		r.configAt(d, at(l1, r.f.Bucket))
		r.send(token("for-l1"))
		r.configAt(d, at(l2, r.f.Bucket))
		r.send(token("for-l2"))
	}
	r.until("mounted at l2", func(s storage.DriveStatus) bool {
		r.m.mu.Lock()
		defer r.m.mu.Unlock()
		return mounted(s) && strings.Contains(r.m.o.Name, "other")
	})
	from := saw.n()
	write(t, r.m.vfs(), "g", "more")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })
	require.NotContains(t, saw.since(from), "for-l1")
	_, _, ok := r.f.Object("other/g")
	require.True(t, ok)
}

// A drive that moves to another location uploads what waits for the old one with the old location's token, which
// rport doesn't send any more; the new one gets the new token.
func TestMoveToAnotherLocationKeepsTheOldToken(t *testing.T) {
	saw := &sawTokens{}
	r := start(t, func(e *Env) {
		e.Client.HTTP = &http.Client{Transport: saw}
		e.TokenWait, e.MoveWait = 200*time.Millisecond, 300*time.Millisecond
	})
	d := storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}
	r.configAt(d, at(l1, r.f.Bucket))
	r.until("mounted", mounted)
	r.send(token("a1"))
	write(t, r.m.vfs(), "f", "data")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })
	write(t, r.m.vfs(), "g", "more")
	r.f.RequireToken("b2") // a1 is refused for a while
	r.until("it waits", func(s storage.DriveStatus) bool { return s.UnsavedN == 1 })

	r.configAt(d, at(l2, r.f.Bucket))
	r.send(token("b2"))
	r.until("the move waits", func(s storage.DriveStatus) bool { return mounted(s) && strings.Contains(s.Message, "upload") })
	time.Sleep(500 * time.Millisecond)
	mounts, _, _, _ := r.m.state()
	require.Equal(t, 1, mounts, "not moved while the old token is good")

	from := saw.n()
	r.f.RequireToken("a1", "b2")
	r.until("moved", func(s storage.DriveStatus) bool {
		n, _, _, _ := r.m.state()
		return mounted(s) && n == 2
	})
	_, _, ok := r.f.Object("procy/g")
	require.True(t, ok, "uploaded to the old location")
	old := saw.sentFor(from, "procy")
	require.NotEmpty(t, old)
	require.NotContains(t, old, "b2", "with the old location's token")
	write(t, r.m.vfs(), "h", "new")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 11 })
	_, _, ok = r.f.Object("other/h")
	require.True(t, ok)
	require.NotContains(t, saw.sentFor(from, "other"), "a1")
	require.NoError(t, r.stopped(5))
}

// If the old location's token runs out before its files are uploaded, the drive moves anyway; the files stay in the
// cache, and the status says so.
func TestMoveWhenTheOldTokenRunsOut(t *testing.T) {
	r := start(t, func(e *Env) { e.TokenWait, e.MoveWait = 200*time.Millisecond, 300*time.Millisecond })
	d := storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}
	r.configAt(d, at(l1, r.f.Bucket))
	r.until("mounted", mounted)
	r.send(tokenUntil("a1", time.Now().Add(ahead+3*time.Second)))
	write(t, r.m.vfs(), "g", "more")
	r.f.RequireToken("b2") // a1 is refused
	r.until("it waits", func(s storage.DriveStatus) bool { return s.UnsavedN == 1 })
	old := cacheFolder(&config{location: at(l1, r.f.Bucket), drive: d, cacheDir: r.cache})

	r.configAt(d, at(l2, r.f.Bucket))
	r.send(token("b2"))
	s := r.until("moved", func(s storage.DriveStatus) bool {
		n, _, _, _ := r.m.state()
		return mounted(s) && n == 2 && strings.Contains(s.Message, "waiting for access to the old location")
	})
	require.Equal(t, int64(1), s.UnsavedN)
	write(t, r.m.vfs(), "h", "new")
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UploadedB == 3 })
	_, _, ok := r.f.Object("other/h")
	require.True(t, ok)
	require.DirExists(t, old, "the old cache stays")
	require.ErrorIs(t, r.stopped(2), ErrUnsaved)
	require.Equal(t, 1, unsavedIn(r.cache))
}

// leave makes a helper that leaves a file unsaved in the cache for a drive, and stops.
func leave(t *testing.T, d storage.Drive, l storage.Location) *run {
	r := start(t, func(e *Env) { e.TokenWait = 100 * time.Millisecond })
	r.configAt(d, at(l, r.f.Bucket))
	r.until("mounted", mounted)
	r.send(token("t0"))
	write(t, r.m.vfs(), "f", "data")
	r.f.RequireToken("t1") // t0 is refused now
	require.ErrorIs(t, r.stopped(1), ErrUnsaved)
	return r
}

// next is a helper with the cache and bucket of r.
func next(t *testing.T, r *run) *run {
	r2 := start(t, func(e *Env) { e.Client.Endpoint = r.f.URL; e.TokenWait = 200 * time.Millisecond })
	r2.f, r2.cache = r.f, r.cache
	return r2
}

// Files left for another folder of the same location are uploaded there with the drive's token.
func TestFilesOfTheOldFolderAreUploaded(t *testing.T) {
	r := leave(t, storage.Drive{ID: "d1", Mount: "/mnt/x", Prefix: "a/", SaveAfterS: 1}, l1)
	r2 := next(t, r)
	r2.configAt(storage.Drive{ID: "d1", Mount: "/mnt/x", Prefix: "b/", SaveAfterS: 1}, at(l1, r.f.Bucket))
	s := r2.until("it says so", func(s storage.DriveStatus) bool { return strings.Contains(s.Message, "saved before the drive moved") })
	require.Equal(t, storage.DriveMounted, s.State)
	require.Equal(t, int64(1), s.UnsavedN)
	r2.send(token("t1"))
	r2.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 && s.Message == "" })
	_, _, ok := r.f.Object("procy/a/f")
	require.True(t, ok)
	require.NoError(t, r2.stopped(2))
	dirs, _ := filepath.Glob(filepath.Join(r.cache, "*", "cache"))
	require.Len(t, dirs, 1, "the old folder is gone")
}

// Files left for another location stay, and the status tells of them.
func TestFilesOfAnotherLocationStay(t *testing.T) {
	r := leave(t, storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, l1)
	r2 := next(t, r)
	r2.configAt(storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}, at(l2, r.f.Bucket))
	r2.send(token("t1"))
	s := r2.until("it says so", func(s storage.DriveStatus) bool { return strings.Contains(s.Message, "old location") })
	require.Equal(t, int64(1), s.UnsavedN)
	time.Sleep(300 * time.Millisecond)
	_, _, ok := r.f.Object("procy/f")
	require.False(t, ok, "not with the token of another location")
	require.ErrorIs(t, r2.stopped(2), ErrUnsaved)
	require.Equal(t, 1, unsavedIn(r.cache))
}

// The folders of old places that have nothing to upload are deleted.
func TestCleanOldFoldersGo(t *testing.T) {
	r := start(t, nil)
	r.configAt(storage.Drive{ID: "d1", Mount: "/mnt/x", Prefix: "a/"}, at(l1, r.f.Bucket))
	r.until("mounted", mounted)
	require.NoError(t, r.stopped(2))
	r2 := next(t, r)
	r2.configAt(storage.Drive{ID: "d1", Mount: "/mnt/x", Prefix: "b/"}, at(l1, r.f.Bucket))
	r2.until("mounted", mounted)
	require.Eventually(t, func() bool {
		dirs, _ := filepath.Glob(filepath.Join(r.cache, "*", "cache"))
		return len(dirs) == 1
	}, 5*time.Second, 50*time.Millisecond)
}

// A drive that is set back to its location while a move waits gets the tokens that rport sends for it.
func TestBackToTheLocationWhileAMoveWaits(t *testing.T) {
	r := start(t, func(e *Env) { e.TokenWait, e.MoveWait = 200*time.Millisecond, 300*time.Millisecond })
	d := storage.Drive{ID: "d1", Mount: "/mnt/x", SaveAfterS: 1}
	r.configAt(d, at(l1, r.f.Bucket))
	r.until("mounted", mounted)
	r.send(token("a1"))
	write(t, r.m.vfs(), "f", "data")
	r.f.RequireToken("a2") // a1 was revoked
	r.configAt(d, at(l2, r.f.Bucket))
	r.until("the move waits", func(s storage.DriveStatus) bool { return mounted(s) && strings.Contains(s.Message, "upload") })
	r.configAt(d, at(l1, r.f.Bucket))
	r.send(token("a2"))
	r.until("uploaded", func(s storage.DriveStatus) bool { return s.UnsavedN == 0 && s.UploadedB == 4 })
	_, _, ok := r.f.Object("procy/f")
	require.True(t, ok)
	mounts, _, _, _ := r.m.state()
	require.Equal(t, 1, mounts)
}

// The folder of a cache that was open when the program or the computer stopped isn't deleted: its next opening may
// find files written then.
func TestCrashedOldFolderStays(t *testing.T) {
	r := start(t, nil)
	old := filepath.Join(r.cache, "00112233aabbccdd")
	require.NoError(t, os.MkdirAll(filepath.Join(old, "cache", "files"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(old, "cache", "open"), nil, 0o600))
	clean := filepath.Join(r.cache, "0011223344556677")
	require.NoError(t, os.MkdirAll(filepath.Join(clean, "cache", "files"), 0o700))
	r.configAt(storage.Drive{ID: "d1", Mount: "/mnt/x"}, at(l1, r.f.Bucket))
	s := r.until("it says so", func(s storage.DriveStatus) bool { return strings.Contains(s.Message, "isn't known") })
	require.Equal(t, int64(1), s.UnsavedN)
	require.DirExists(t, old)
	require.NoDirExists(t, clean)
	require.ErrorIs(t, r.stopped(2), ErrUnsaved)
}
