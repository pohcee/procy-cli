// Package fakebucket is a cloud drive's bucket for tests: a fake Google Cloud Storage bucket (gcstest), what others
// do in it, and a line to it that can be down or break.
package fakebucket

import (
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pohcee/procy-server/share/storage/gcs"
	"github.com/pohcee/procy-server/share/storage/gcs/gcstest"

	"github.com/pohcee/procy-cli/drive/internal/gcsremote"
)

// Bucket is the drive's folder in a fake bucket.
type Bucket struct {
	F      *gcstest.Fake
	Prefix string
	down   atomic.Bool
	cut    atomic.Pointer[func() bool]

	mu    sync.Mutex
	clock time.Time // of what others write, as the fake Procy server's
}

// New makes one; it ends with the test.
func New(t testing.TB) *Bucket {
	return &Bucket{F: gcstest.New(t), Prefix: "drive/", clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// Write changes a file as another program would: each time 2 seconds later.
func (b *Bucket) Write(name, data string) {
	b.mu.Lock()
	b.clock = b.clock.Add(2 * time.Second)
	at := b.clock
	b.mu.Unlock()
	b.F.PutObject(b.Prefix+name, []byte(data), at)
}

// WriteAt is Write with a modification time.
func (b *Bucket) WriteAt(name, data string, mtime int64) {
	b.F.PutObject(b.Prefix+name, []byte(data), time.Unix(0, mtime))
}

// Read returns a file.
func (b *Bucket) Read(name string) (string, bool) {
	data, _, ok := b.F.Object(b.Prefix + name)
	return string(data), ok
}

// Names are those of the files, without folder placeholders.
func (b *Bucket) Names() []string {
	var all []string
	for _, n := range b.F.Names() {
		if rest, ok := strings.CutPrefix(n, b.Prefix); ok && rest != "" && !strings.HasSuffix(rest, "/") {
			all = append(all, rest)
		}
	}
	slices.Sort(all)
	return all
}

// Delete deletes a file.
func (b *Bucket) Delete(name string) { b.F.DeleteObject(b.Prefix + name) }

// Down refuses all requests while it is set.
func (b *Bucket) Down(down bool) { b.down.Store(down) }

// CutSome breaks a request when cut says so: before it arrives, or after (its answer is lost).
func (b *Bucket) CutSome(cut func() bool) { b.cut.Store(&cut) }

var flip atomic.Int64

// RoundTrip is the line.
func (b *Bucket) RoundTrip(r *http.Request) (*http.Response, error) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	if b.down.Load() {
		return nil, refused
	}
	if cut := b.cut.Load(); cut != nil && (*cut)() {
		if flip.Add(1)%2 == 0 {
			return nil, refused
		}
		resp, err := http.DefaultTransport.RoundTrip(r) // it arrives, but the answer doesn't
		if err == nil {
			_ = resp.Body.Close()
		}
		return nil, errors.New("connection reset by peer")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Remote is a cloud drive of the bucket, over the line.
func (b *Bucket) Remote(t testing.TB) *gcsremote.Remote {
	o := b.F.Options()
	o.HTTP = &http.Client{Transport: b}
	c, err := gcs.New(o)
	if err != nil {
		t.Fatal(err)
	}
	r, err := gcsremote.New(gcsremote.Options{Client: c, Prefix: b.Prefix, CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
