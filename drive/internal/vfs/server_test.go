package vfs

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// These tests need a real server with a saved sign-in for a device. What somebody else does there, and what the device
// has in the end, goes over a second drive.
// PROCY_TEST_SERVER   where it takes drives: ws://127.0.0.1:1234/api/v1/ws/remote-sessions
// PROCY_TEST_AUTH     user:password
// PROCY_TEST_DEVICE   its id
// PROCY_TEST_PATH     a folder there that may be written to, for SFTP
// PROCY_TEST_SHARE    or a share, and PROCY_TEST_HOST, which has it
// PROCY_TEST_FOLDER   the folder of PROCY_TEST_PATH on this computer, if the device is this one; optional
// PROCY_TEST_RESTART  an address that restarts the server; optional

// line is a connection to the server that is slow, or breaks.
type line struct {
	to    string
	delay time.Duration // each way
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func newLine(t *testing.T, to string, delay time.Duration) (l *line, addr string) {
	l = &line{to: to, delay: delay, conns: map[net.Conn]struct{}{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close(); l.cut() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d, err := net.Dial("tcp", to) //nolint:gosec // G704: a test
			if err != nil {
				_ = c.Close()
				continue
			}
			l.mu.Lock()
			l.conns[c], l.conns[d] = struct{}{}, struct{}{}
			l.mu.Unlock()
			go l.copy(c, d)
			go l.copy(d, c)
		}
	}()
	return l, ln.Addr().String()
}

func (l *line) copy(to, from net.Conn) {
	type piece struct {
		b  []byte
		at time.Time
	}
	pieces := make(chan piece, 4096)
	go func() {
		for p := range pieces {
			time.Sleep(time.Until(p.at))
			_, _ = to.Write(p.b)
		}
		_ = to.Close()
	}()
	for {
		b := make([]byte, 64<<10)
		n, err := from.Read(b)
		if n > 0 {
			pieces <- piece{b[:n], time.Now().Add(l.delay)}
		}
		if err != nil {
			close(pieces)
			return
		}
	}
}

func (l *line) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for c := range l.conns {
		_ = c.Close()
	}
	clear(l.conns)
}

// deviceDir is the folder on the device.
type deviceDir struct {
	r   *remote.Client
	dir string
}

func (d deviceDir) write(t *testing.T, name, data string) {
	t.Helper()
	if _, err := d.r.Put(t.Context(), d.dir+"/"+name, int64(len(data)), time.Now().UnixNano(), nil, strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

func (d deviceDir) read(t *testing.T, name string) string {
	t.Helper()
	var b bytes.Buffer
	if _, err := d.r.Read(t.Context(), d.dir+"/"+name, 0, 0, nil, func(p []byte) error { _, err := b.Write(p); return err }); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func (d deviceDir) all(t *testing.T) (contents []string) {
	t.Helper()
	list, err := d.r.List(t.Context(), d.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		contents = append(contents, d.read(t, e.Name))
	}
	slices.Sort(contents)
	return contents
}

func (d deviceDir) removeAll(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	list, err := d.r.List(ctx, d.dir)
	for _, e := range list {
		err = errors.Join(err, d.r.Remove(ctx, d.dir+"/"+e.Name, e.Dir))
	}
	if err = errors.Join(err, d.r.Remove(ctx, d.dir, true)); err != nil {
		t.Log("what the test left can't be removed:", err)
	}
}

func connect(t *testing.T, address string, target remote.Target) *remote.Client {
	t.Helper()
	header := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(os.Getenv("PROCY_TEST_AUTH")))}}
	c := remote.New(remote.Options{URL: address, Target: target, Header: func(context.Context) (http.Header, error) { return header, nil }})
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { c.Run(ctx); close(over) }()
	t.Cleanup(func() { cancel(); <-over })
	deadline := time.After(30 * time.Second)
	for {
		s, changed := c.State()
		if s.Phase == remote.Connected {
			return c
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("not connected: %+v", s)
		}
	}
}

func withServer(t *testing.T, delay time.Duration) (*computer, *line, deviceDir) {
	at := os.Getenv("PROCY_TEST_SERVER")
	if at == "" {
		t.Skip("PROCY_TEST_SERVER isn't set")
	}
	u, err := url.Parse(at)
	if err != nil {
		t.Fatal(err)
	}
	l, addr := newLine(t, u.Host, delay)
	u.Host = addr
	target := remote.Target{ClientID: os.Getenv("PROCY_TEST_DEVICE"), Computer: "pc", App: "test"}
	target.Kind, target.Path = remote.KindSFTP, os.Getenv("PROCY_TEST_PATH")
	step := time.Second
	if share := os.Getenv("PROCY_TEST_SHARE"); share != "" {
		target.Kind, target.Path, target.Host, target.Share = remote.KindSMB, "", os.Getenv("PROCY_TEST_HOST"), share
		step = 100 * time.Nanosecond
	}
	dev := deviceDir{connect(t, at, target), fmt.Sprintf("procy-test-%d", rand.Uint64())} //nolint:gosec // G404: a test
	if err := dev.r.Mkdir(t.Context(), dev.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dev.removeAll(t) })
	target.Path = strings.TrimPrefix(target.Path+"/"+dev.dir, "/")
	if target.Kind == remote.KindSFTP {
		target.Path = "/" + target.Path
	}
	p := &computer{t: t, r: connect(t, u.String(), target)}
	p.v, err = New(p.r, Options{Cache: cache.Options{
		Dir: t.TempDir(), Computer: "pc", TimeStep: step, SaveAfter: 20 * time.Millisecond,
		Notice: func(n cache.Notice) { p.mu.Lock(); p.notices = append(p.notices, n); p.mu.Unlock() },
	}, WindowsNames: target.Kind == remote.KindSMB})
	p.must(err)
	t.Cleanup(p.v.Close)
	return p, l, dev
}

func (p *computer) flush(limit time.Duration) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.ctx(), limit)
	defer cancel()
	if p.v.Cache().Flush(ctx) != nil {
		p.t.Fatalf("not saved: %+v", p.v.Cache().Pending())
	}
}

func TestServerWaysToSave(t *testing.T) {
	for way, save := range ways {
		t.Run(way, func(t *testing.T) {
			p, _, dev := withServer(t, 0)
			dev.write(t, "doc.txt", "one")
			if got := p.read("doc.txt"); got != "one" {
				t.Fatal(got)
			}
			for _, data := range []string{"two", "three", "four"} {
				save(p, "doc.txt", data)
				p.flush(20 * time.Second)
			}
			if got := dev.all(t); !slices.Equal(got, []string{"four"}) || len(p.told()) != 0 {
				t.Fatal(got, p.told())
			}
			time.Sleep(time.Duration(700+rand.IntN(600)) * time.Millisecond) //nolint:gosec // G404: a test
			dev.write(t, "doc.txt", "theirs")
			save(p, "doc.txt", "five")
			p.flush(20 * time.Second)
			if got := dev.all(t); !slices.Equal(got, []string{"five", "theirs"}) || len(p.told()) != 1 {
				t.Fatal(got, p.told())
			}
		})
	}
}

// The line breaks again and again while files are saved. All of it arrives, and no file is ever half of two versions.
func TestServerBreaks(t *testing.T) {
	p, l, dev := withServer(t, time.Millisecond)
	stop := make(chan struct{})
	var cutting sync.WaitGroup
	cutting.Go(func() {
		for {
			select {
			case <-time.After(rand.N(700 * time.Millisecond)): //nolint:gosec // G404: a test
				l.cut()
			case <-stop:
				return
			}
		}
	})
	want := []string{}
	for i := range 6 {
		last := ""
		name := fmt.Sprintf("f%d", i)
		for version := range 3 {
			last = strings.Repeat(fmt.Sprintf("%s version %d|", name, version), 200_000)
			for begin := time.Now(); ; time.Sleep(50 * time.Millisecond) { // a new file can't be made without a connection
				h, err := p.dir(name).Create(p.ctx(), name, Mode{Write: true, Cut: true})
				if err == nil {
					_, err = h.WriteAt(p.ctx(), []byte(last), 0)
					h.Close()
					p.must(err)
					break
				}
				if time.Since(begin) > 30*time.Second {
					t.Fatal(err)
				}
			}
			time.Sleep(rand.N(400 * time.Millisecond)) //nolint:gosec // G404: a test
		}
		want = append(want, last)
	}
	time.Sleep(3 * time.Second)
	close(stop)
	cutting.Wait()
	p.flush(2 * time.Minute)
	got := dev.all(t)
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("%.20s isn't there", w)
		}
	}
	t.Logf("%d files, told: %v", len(got), p.told())
	for _, g := range got {
		if k := len("f0 version 0|"); len(g) != 200_000*k || strings.Count(g, g[:k]) != 200_000 {
			t.Errorf("a file of %d bytes isn't one of the versions: %.20q", len(g), g)
		}
	}
}

// In a folder that can't be written to, files can only be rewritten in place, so breaks leave them damaged.
func TestServerInPlace(t *testing.T) {
	here := os.Getenv("PROCY_TEST_FOLDER")
	if here == "" {
		t.Skip("PROCY_TEST_FOLDER isn't set")
	}
	p, l, dev := withServer(t, 5*time.Millisecond)
	dev.write(t, "f", "old")
	folder := filepath.Join(here, dev.dir)
	p.must(os.Chmod(folder, 0o500))                   //nolint:gosec // G302: a folder
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) //nolint:gosec // G302: a folder
	damaged := 0
	last := "old"
	for version := range 12 {
		if got := p.read("f"); got != last {
			t.Fatalf("%d bytes, not %d", len(got), len(last))
		}
		last = strings.Repeat(fmt.Sprintf("version %02d|", version), 800_000+version)
		p.write("f", last)
		for range 3 {
			time.Sleep(20*time.Millisecond + rand.N(150*time.Millisecond)) //nolint:gosec // G404: a test
			l.cut()
			if b, err := os.ReadFile(filepath.Join(folder, "f")); err == nil && len(b) == len(last)+1 && b[len(b)-1] == 0 { //nolint:gosec // G304: a test
				damaged++
			}
		}
		p.flush(time.Minute)
		if got := dev.read(t, "f"); got != last || len(p.told()) != 0 {
			t.Fatalf("%d bytes, not %d; told %v", len(got), len(last), p.told())
		}
	}
	t.Logf("damaged %d times", damaged)
	if damaged == 0 {
		t.Error("it was never damaged, so this has tested nothing")
	}
}

func TestServerRestarts(t *testing.T) {
	restart := os.Getenv("PROCY_TEST_RESTART")
	if restart == "" {
		t.Skip("PROCY_TEST_RESTART isn't set")
	}
	p, _, dev := withServer(t, 5*time.Millisecond)
	data := strings.Repeat("0123456789abcdef", 4<<20/16*10)
	p.write("big", data)
	time.Sleep(60 * time.Millisecond)
	res, err := http.Get(restart) //nolint:gosec // G107: a test
	p.must(err)
	_ = res.Body.Close()
	p.write("small", "after")
	p.flush(time.Minute)
	if got := dev.all(t); !slices.Equal(got, []string{data, "after"}) {
		t.Fatal(len(got), p.told())
	}
	if got := p.read("big"); got != data {
		t.Fatal(len(got))
	}
}

// 60 ms from here to the server and back.
func TestServerSpeed(t *testing.T) {
	p, _, dev := withServer(t, 30*time.Millisecond)
	big := bytes.Repeat([]byte("0123456789abcdef"), 64<<20/16)
	begin := time.Now()
	p.write("big", string(big))
	p.flush(2 * time.Minute)
	t.Logf("64 MiB saved in %.1f s", time.Since(begin).Seconds())
	p.v.Cache().Remove("big", nil)
	begin = time.Now()
	h, err := p.v.Lookup(p.ctx(), "big")
	p.must(err)
	f, err := h.Open(p.ctx(), Mode{})
	p.must(err)
	buf, n := make([]byte, 128<<10), int64(0)
	for {
		k, err := f.ReadAt(p.ctx(), buf, n)
		n += int64(k)
		if err == io.EOF {
			break
		}
		p.must(err)
	}
	f.Close()
	t.Logf("%d MiB read in %.1f s", n>>20, time.Since(begin).Seconds())
	begin = time.Now()
	for i := range 300 {
		p.write(fmt.Sprintf("small%03d", i), "something")
	}
	t.Logf("300 small files written in %.1f s", time.Since(begin).Seconds())
	p.flush(2 * time.Minute)
	t.Logf("and saved after %.1f s", time.Since(begin).Seconds())
	if got := len(dev.all(t)); got != 301 {
		t.Fatal(got)
	}
}

func TestServerTree(t *testing.T) {
	p, _, dev := withServer(t, 0)
	_, err := p.dir("x").Mkdir(p.ctx(), "dir")
	p.must(err)
	p.write("dir/a", "1")
	p.write("ünï cöde ☕", "2")
	p.rename("dir/a", "dir/b")
	p.flush(20 * time.Second)
	p.rename("dir", "moved")
	if got := p.read("moved/b"); got != "1" {
		t.Fatal(got)
	}
	if got := dev.read(t, "moved/b"); got != "1" {
		t.Fatal(got)
	}
	if got := p.names(""); len(got) != 2 {
		t.Fatal(got)
	}
	p.remove("moved/b")
	p.remove("moved")
	if got := dev.all(t); !slices.Equal(got, []string{"2"}) {
		t.Fatal(got)
	}
}

// The time is set only of the file that was seen: else what somebody else made of it would be taken for that.
func TestServerSetTime(t *testing.T) {
	_, _, dev := withServer(t, 0)
	dev.write(t, "f", "one")
	path := dev.dir + "/f"
	was, err := dev.r.Stat(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if was, err = dev.r.SetTime(t.Context(), path, was.MTime-int64(time.Hour), was.Expected()); err != nil {
		t.Fatal(err)
	}
	dev.write(t, "f", "theirs")
	e, err := dev.r.SetTime(t.Context(), path, was.MTime-int64(time.Hour), was.Expected())
	if err == nil && e.Size != was.Size {
		t.Skip("an older server, which doesn't check")
	}
	if remote.Code(err) != remote.CodeChanged {
		t.Fatal(e, err)
	}
}

func TestServerRenameExpects(t *testing.T) {
	p, _, dev := withServer(t, 0)
	dev.write(t, "f", "one")
	dev.write(t, "new", "ours")
	from, to := dev.dir+"/new", dev.dir+"/f"
	was, err := dev.r.Stat(t.Context(), to)
	p.must(err)
	dev.write(t, "f", "theirs")
	for _, x := range []*remote.Expect{was.Expected(), {Absent: true}} {
		if _, err := dev.r.Rename(t.Context(), from, to, true, x); remote.Code(err) != remote.CodeChanged {
			t.Fatal(err)
		}
	}
	now, err := dev.r.Stat(t.Context(), to)
	p.must(err)
	_, err = dev.r.Rename(t.Context(), from, to, true, now.Expected())
	p.must(err)
	if got := p.read("f"); got != "ours" {
		t.Fatal(got)
	}
	p.rename("f", "F") // the same file for a share
	if got := dev.all(t); !slices.Equal(got, []string{"ours"}) || len(p.told()) != 0 {
		t.Fatal(got, p.told())
	}
}
