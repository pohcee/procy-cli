package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// computer is one with the drive.
type computer struct {
	t  *testing.T
	s  *server
	r  Remote
	v  *VFS
	by string // the program

	mu      sync.Mutex
	notices []cache.Notice
}

func newComputer(t *testing.T, s *server, name string, change func(*Options)) *computer {
	t.Helper()
	p := &computer{t: t, s: s}
	foldCase := false
	if s.bucket != nil {
		p.r = remoteOf(t, s.bucket)
	} else {
		r := remote.New(remote.Options{
			URL: s.Socket(), Target: remote.Target{Kind: remote.KindSFTP, ClientID: "c1"},
			Header: func(context.Context) (http.Header, error) { return nil, nil },
		}.Quick())
		ctx, cancel := context.WithCancel(context.Background())
		over := make(chan struct{})
		go func() { r.Run(ctx); close(over) }()
		t.Cleanup(func() { cancel(); <-over })
		p.r, foldCase = r, s.Server.Storage.FoldCase
	}
	o := Options{Cache: cache.Options{
		Dir: t.TempDir(), Computer: name, SaveAfter: 20 * time.Millisecond, IdleAfter: 200 * time.Millisecond,
		Patience: 50 * time.Millisecond, Retry: 50 * time.Millisecond, FoldCase: foldCase,
		Notice: func(n cache.Notice) { p.mu.Lock(); p.notices = append(p.notices, n); p.mu.Unlock() },
	}}
	if change != nil {
		change(&o)
	}
	if s.bucket != nil {
		o.Cache.TimeStep = time.Second // what a bucket keeps
	}
	v, err := New(p.r, o)
	p.must(err)
	p.v = v
	t.Cleanup(v.Close)
	return p
}

func (p *computer) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *computer) ctx() context.Context { return As(p.t.Context(), p.by) }

func (p *computer) dir(name string) *Node {
	p.t.Helper()
	n, err := p.v.Lookup(p.ctx(), path.Dir("/"+name))
	p.must(err)
	return n
}

func (p *computer) create(name string, m Mode) *Handle {
	p.t.Helper()
	h, err := p.dir(name).Create(p.ctx(), path.Base(name), m)
	p.must(err)
	return h
}

func (p *computer) write(name, data string) {
	p.t.Helper()
	h := p.create(name, Mode{Cut: true})
	_, err := h.WriteAt(p.ctx(), []byte(data), 0)
	p.must(err)
	h.Close()
}

func (p *computer) tryRead(name string) (string, error) {
	n, err := p.v.Lookup(p.ctx(), name)
	if err != nil {
		return "", err
	}
	h, err := n.Open(p.ctx(), Mode{})
	if err != nil {
		return "", err
	}
	defer h.Close()
	var all []byte
	for buf := make([]byte, 128<<10); ; {
		k, err := h.ReadAt(p.ctx(), buf, int64(len(all)))
		all = append(all, buf[:k]...)
		if errors.Is(err, io.EOF) {
			return string(all), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func (p *computer) read(name string) string {
	p.t.Helper()
	s, err := p.tryRead(name)
	p.must(err)
	return s
}

func (p *computer) rename(from, to string) {
	p.t.Helper()
	p.must(p.dir(from).Rename(p.ctx(), path.Base(from), p.dir(to), path.Base(to), true))
}

func (p *computer) remove(name string) {
	p.t.Helper()
	p.must(p.dir(name).Remove(p.ctx(), path.Base(name)))
}

func (p *computer) names(dir string) []string {
	p.t.Helper()
	n, err := p.v.Lookup(p.ctx(), dir)
	p.must(err)
	all, err := n.List(p.ctx())
	p.must(err)
	names := []string{}
	for _, a := range all {
		names = append(names, a.Name)
	}
	return names
}

func (p *computer) settle() {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.ctx(), 20*time.Second)
	defer cancel()
	if p.v.Cache().Flush(ctx) != nil {
		p.t.Fatalf("not saved: %+v", p.v.Cache().Pending())
	}
}

func (p *computer) told() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	kinds := []string{}
	for _, n := range p.notices {
		kinds = append(kinds, n.Kind)
	}
	return kinds
}

// device returns what is on the device, with the names of copies cut after their kind.
func device(s *server) map[string]string {
	all := map[string]string{}
	for _, name := range s.Storage.Names() {
		data, _ := s.Storage.Read(name)
		if i := strings.Index(name, " ("); i >= 0 {
			name = name[:i+2+strings.IndexByte(name[i+2:], ',')]
		}
		all[name] = data
	}
	return all
}

func (p *computer) device(want map[string]string) {
	p.t.Helper()
	if got := device(p.s); fmt.Sprint(got) != fmt.Sprint(want) {
		p.t.Fatalf("the device has\n%v, not\n%v", got, want)
	}
}

func TestTree(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("a.txt", "a")
	s.Storage.Write("sub/deep/b.txt", "b")
	p := newComputer(t, s, "pc", nil)
	if got := p.names(""); !slices.Equal(got, []string{"a.txt", "sub"}) {
		t.Fatal(got)
	}
	if got := p.read("sub/deep/b.txt"); got != "b" {
		t.Fatal(got)
	}
	if _, err := p.tryRead("sub/none"); err != syscall.ENOENT { //nolint:errorlint // what the mount gets
		t.Fatal(err)
	}
}

func TestChangesInTheTree(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("old/f", "f")
	p := newComputer(t, s, "pc", nil)
	ctx := t.Context()
	_, err := p.v.Root().Mkdir(ctx, "new")
	p.must(err)
	_, err = p.v.Root().Mkdir(ctx, "new")
	if Errno(err) != syscall.EEXIST {
		t.Fatal(err)
	}
	p.write("new/a", "one")
	p.write("new/b", "two")
	if got := p.names("new"); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatal(got)
	}
	if Errno(p.v.Root().Remove(ctx, "new")) != syscall.ENOTEMPTY {
		t.Fatal("a folder with files that aren't saved is gone")
	}
	p.rename("new", "other")
	p.rename("other/a", "old/a")
	p.remove("other/b")
	p.remove("other")
	p.rename("old/f", "g")
	if got := p.read("old/a"); got != "one" {
		t.Fatal(got)
	}
	p.settle()
	p.device(map[string]string{"old/a": "one", "g": "f"})
	if got := p.names(""); !slices.Equal(got, []string{"g", "old"}) {
		t.Fatal(got)
	}
	if _, err := p.v.Root().Create(ctx, "g", Mode{New: true}); Errno(err) != syscall.EEXIST {
		t.Fatal(err)
	}
	if n := p.told(); len(n) != 0 {
		t.Fatal(n)
	}
}

// How programs save a file. Each does it after it has read the old version.
var ways = map[string]func(p *computer, name, data string){
	"in place": func(p *computer, name, data string) { p.write(name, data) },
	"in place, cut at the end": func(p *computer, name, data string) {
		h := p.create(name, Mode{})
		_, err := h.WriteAt(p.ctx(), []byte(data), 0)
		p.must(err)
		p.must(h.Truncate(p.ctx(), int64(len(data))))
		h.Close()
	},
	"new file over the old": func(p *computer, name, data string) { // most editors
		p.write(name+".tmp", data)
		p.rename(name+".tmp", name)
	},
	"new file over the old, saved before": func(p *computer, name, data string) {
		p.write(name+".tmp", data)
		p.settle()
		p.rename(name+".tmp", name)
	},
	"old one aside": func(p *computer, name, data string) { // Word
		p.write("~new.tmp", data)
		p.rename(name, "~old.tmp")
		p.rename("~new.tmp", name)
		p.remove("~old.tmp")
	},
	"old one aside, saved before": func(p *computer, name, data string) {
		p.write("~new.tmp", data)
		p.settle()
		p.rename(name, "~old.tmp")
		p.rename("~new.tmp", name)
		p.settle()
		p.remove("~old.tmp")
	},
	"backup": func(p *computer, name, data string) { // vim
		p.rename(name, name+"~")
		p.write(name, data)
		p.remove(name + "~")
	},
}

func TestWaysToSave(t *testing.T) {
	for way, save := range ways {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			s := fakeServer(t)
			s.Server.Storage.Precision = time.Second
			s.Storage.Write("doc.txt", "one")
			p := newComputer(t, s, "pc", nil)
			p.read("doc.txt")
			save(p, "doc.txt", "two")
			save(p, "doc.txt", "three")
			if got := p.read("doc.txt"); got != "three" {
				t.Fatal(got)
			}
			p.settle()
			save(p, "doc.txt", "four")
			p.settle()
			p.device(map[string]string{"doc.txt": "four"})
			if got := p.names(""); !slices.Equal(got, []string{"doc.txt"}) {
				t.Fatal(got)
			}
			if n := p.told(); len(n) != 0 {
				t.Fatal(n)
			}
		})
	}
}

// Whatever way a program saves, what somebody else wrote meanwhile isn't lost, nor is ours.
func TestWaysToSaveAfterAChange(t *testing.T) {
	for way, save := range ways {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			s := newServer(t)
			s.Storage.Write("doc.txt", "one")
			p := newComputer(t, s, "pc", nil)
			p.read("doc.txt")
			s.Storage.Write("doc.txt", "theirs")
			save(p, "doc.txt", "two")
			p.settle()
			save(p, "doc.txt", "three")
			p.settle()
			got := device(s)
			have := map[string]bool{}
			for _, data := range got {
				have[data] = true
			}
			if !have["theirs"] || !have["three"] || len(got) != 2 {
				t.Fatalf("%v", s.Storage.Names())
			}
			if n := p.told(); len(n) != 1 {
				t.Fatalf("%v", n)
			}
		})
	}
}

func TestWaysToSaveWithBreaks(t *testing.T) {
	for _, inPlace := range []bool{false, true} {
		for way, save := range ways {
			t.Run(fmt.Sprint(way, inPlace), func(t *testing.T) { waysWithBreaks(t, save, inPlace) })
		}
	}
}

func waysWithBreaks(t *testing.T, save func(p *computer, name, data string), inPlace bool) {
	t.Parallel()
	s := newServer(t)
	if s.Server != nil {
		s.InPlace = inPlace
	} else if inPlace {
		t.Skip("a bucket has no saving in place")
	}
	s.Storage.Write("doc.txt", "0")
	p := newComputer(t, s, "pc", nil)
	p.read("doc.txt")
	var mu sync.Mutex
	calm := 0 // a request that breaks off four times in a row fails
	s.cutSome(func() bool {
		mu.Lock()
		defer mu.Unlock()
		if calm--; calm < 0 && rand.N(20) == 0 { //nolint:gosec // G404: a test
			calm = 6
			return true
		}
		return false
	})
	for i := range 8 {
		save(p, "doc.txt", fmt.Sprint("version ", i))
		if i%3 == 0 {
			time.Sleep(30 * time.Millisecond)
		}
	}
	p.settle()
	p.device(map[string]string{"doc.txt": "version 7"})
	if n := p.told(); len(n) != 0 {
		t.Fatal(n)
	}
}

func TestTwoComputers(t *testing.T) {
	s := newServer(t)
	a, b := newComputer(t, s, "a", nil), newComputer(t, s, "b", func(o *Options) { o.Fresh = 50 * time.Millisecond })
	a.write("f", "from a")
	a.settle()
	if got := b.read("f"); got != "from a" {
		t.Fatal(got)
	}
	b.write("f", "from b, longer")
	b.settle()
	// What was read or saved is believed for a few seconds, which are over now.
	n, err := a.v.Lookup(t.Context(), "f")
	a.must(err)
	a.v.mu.Lock()
	n.at = n.at.Add(-freshToRead)
	a.v.mu.Unlock()
	if got := a.read("f"); got != "from b, longer" {
		t.Fatal(got)
	}
	b.read("f")
	a.write("f", "a again")
	b.write("f", "b too")
	a.settle()
	b.settle()
	got := []string{}
	for _, data := range device(s) {
		got = append(got, data)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"a again", "b too"}) {
		t.Fatal(got)
	}
}

func TestChangeBeforeOpenIsNoConflict(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("log", "one\n")
	p := newComputer(t, s, "pc", nil)
	p.names("")
	time.Sleep(1100 * time.Millisecond)
	s.Storage.Write("log", "one\ntwo\n")
	p.write("log", "cleared")
	p.settle()
	p.device(map[string]string{"log": "cleared"})
	s.Storage.Write("log", "one\ntwo\n")
	h := p.create("log", Mode{End: true})
	_, err := h.WriteAt(t.Context(), []byte("three\n"), 0)
	p.must(err)
	h.Close()
	p.settle()
	if got := device(s); len(got) != 1 && got["log"] != "one\ntwo\n" {
		t.Fatal(got)
	}
}

func TestReadOnly(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("f", "x")
	p := newComputer(t, s, "pc", func(o *Options) { o.ReadOnly = true })
	p.read("f")
	ctx, root := t.Context(), p.v.Root()
	f, err := p.v.Lookup(ctx, "f")
	p.must(err)
	_, e1 := root.Create(ctx, "g", Mode{})
	_, e2 := root.Mkdir(ctx, "g")
	_, e3 := f.Open(ctx, Mode{Write: true})
	for _, err := range []error{
		e1, e2, e3, root.Remove(ctx, "f"), root.Rename(ctx, "f", root, "g", true), f.Truncate(ctx, 0), f.SetTime(ctx, time.Now()),
	} {
		if Errno(err) != syscall.EROFS {
			t.Error(err)
		}
	}
}

func TestOtherCase(t *testing.T) {
	s := fakeServer(t)
	s.Server.Storage.FoldCase = true
	s.Storage.Write("Folder/Report.TXT", "one")
	p := newComputer(t, s, "pc", nil)
	if got := p.read("folder/report.txt"); got != "one" {
		t.Fatal(got)
	}
	p.write("FOLDER/REPORT.txt", "two")
	p.settle()
	p.device(map[string]string{"Folder/Report.TXT": "two"})
	p.rename("Folder/Report.TXT", "Folder/report.txt")
	if got := p.names("folder"); !slices.Equal(got, []string{"report.txt"}) {
		t.Fatal(got)
	}
	p.device(map[string]string{"Folder/report.txt": "two"})
}

func TestNames(t *testing.T) {
	s := newServer(t)
	p := newComputer(t, s, "pc", func(o *Options) { o.WindowsNames = true })
	for _, name := range []string{"a:b", "a?", "end.", "end ", "a\x01", "..", "", "a\xff", strings.Repeat("x", 300)} {
		if _, err := p.v.Root().Create(t.Context(), name, Mode{}); err == nil {
			t.Errorf("%q", name)
		}
	}
}

func TestOffline(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("dir/f", "known")
	s.Storage.Write("dir/g", "unknown")
	p := newComputer(t, s, "pc", func(o *Options) { o.Fresh = time.Millisecond })
	p.names("")
	p.read("dir/f")
	s.Down(true)
	time.Sleep(1200 * time.Millisecond)
	if got := p.read("dir/f"); got != "known" {
		t.Fatal(got)
	}
	if _, err := p.tryRead("dir/g"); Errno(err) != syscall.ETIMEDOUT {
		t.Fatal(err)
	}
	p.write("dir/f", "changed")
	p.write("dir/new", "new")
	p.write("dir/tmp", "over")
	p.rename("dir/tmp", "dir/f")
	if got := p.read("dir/f"); got != "over" {
		t.Fatal(got)
	}
	if got := p.names("dir"); !slices.Equal(got, []string{"f", "g", "new"}) {
		t.Fatal(got)
	}
	s.Down(false)
	p.settle()
	p.device(map[string]string{"dir/f": "over", "dir/g": "unknown", "dir/new": "new"})
}

func TestMayRemove(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("dir/f", "x")
	p := newComputer(t, s, "pc", func(o *Options) { o.Patience = 50 * time.Millisecond })
	p.must(p.v.MayRemove(p.ctx(), "dir/f"))
	p.must(p.v.MayRemove(p.ctx(), "dir"))
	if err := p.v.MayRemove(p.ctx(), "dir/g"); err != syscall.ENOENT { //nolint:errorlint // it is that itself
		t.Fatal(err)
	}
	s.Down(true)
	p.write("dir/new", "only here")
	p.must(p.v.MayRemove(p.ctx(), "dir/new"))
	for begin := time.Now(); ; { // it may not know yet that the connection is gone
		err := p.v.MayRemove(p.ctx(), "dir/f")
		if err == syscall.ETIMEDOUT { //nolint:errorlint // it is that itself
			break
		}
		if err != nil || time.Since(begin) > 5*time.Second {
			t.Fatal(err)
		}
	}
	p = newComputer(t, s, "other", func(o *Options) { o.ReadOnly = true })
	if err := p.v.MayRemove(p.ctx(), "dir/f"); err != syscall.EROFS { //nolint:errorlint // it is that itself
		t.Fatal(err)
	}
}

func TestSlowLine(t *testing.T) {
	s := fakeServer(t)
	s.Delay = 30 * time.Millisecond
	big := strings.Repeat("0123456789abcdef", 2<<20) // 32 MiB
	s.Storage.Write("big", big)
	p := newComputer(t, s, "pc", nil)
	begin := time.Now()
	if p.read("big") != big {
		t.Fatal("different")
	}
	t.Logf("32 MiB read in %v", time.Since(begin))
	begin = time.Now()
	p.write("copy", big)
	p.settle()
	t.Logf("32 MiB saved in %v", time.Since(begin))
	begin = time.Now()
	for i := range 200 {
		p.write(fmt.Sprint("small", i), "x")
	}
	here := time.Since(begin)
	p.settle()
	t.Logf("200 small files written in %v, saved in %v", here, time.Since(begin))
	if here > 5*time.Second {
		t.Fatal("programs wait for the line")
	}
}

func TestFolderThatCantBeListed(t *testing.T) {
	s := fakeServer(t)
	p := newComputer(t, s, "pc", nil)
	s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if at == fakeserver.Asked && r.Op == "list" {
			return &fakeserver.Failure{Code: "failed", Message: "The folder has too many files."}
		}
		return nil
	})
	for range 2 {
		if _, err := p.v.Root().List(t.Context()); Errno(err) != syscall.EIO {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.notices) != 1 || p.notices[0].Err != "The folder has too many files." {
		t.Fatalf("%+v", p.notices)
	}
}

func TestHostileServer(t *testing.T) {
	s := newServer(t)
	s.Storage.Write("../../etc/passwd", "x")
	s.Storage.Write("fine", "x")
	p := newComputer(t, s, "pc", nil)
	if got := p.names(""); !slices.Equal(got, []string{"fine"}) {
		t.Fatal(got)
	}
}

// TestManyAtOnce has programs do all sorts of things at the same time, with breaks. Each has its own folder, so it must
// find there what it left.
func TestManyAtOnce(t *testing.T) { manyAtOnce(t) }

// With a clock that stands still most of the time, as that of Windows.
func TestManyAtOnceWithACoarseClock(t *testing.T) {
	coarseClock(t)
	manyAtOnce(t)
}

func coarseClock(t *testing.T) {
	clock = func() time.Time { return time.Now().Truncate(16 * time.Millisecond) }
	t.Cleanup(func() { clock = time.Now })
}

func manyAtOnce(t *testing.T) {
	s := newServer(t)
	p := newComputer(t, s, "pc", func(o *Options) { o.Fresh = 20 * time.Millisecond })
	var mu sync.Mutex
	n := 0
	s.cutSome(func() bool {
		mu.Lock()
		defer mu.Unlock()
		n++
		return n%400 == 0
	})
	var wg sync.WaitGroup
	want := make([]map[string]string, 8)
	for w := range want {
		want[w] = map[string]string{}
		dir := fmt.Sprint("d", w)
		_, err := p.v.Root().Mkdir(t.Context(), dir)
		p.must(err)
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 1)) //nolint:gosec // G404: a test
			has := want[w]
			for i := range 120 {
				a, b := fmt.Sprint(dir, "/f", r.IntN(5)), fmt.Sprint(dir, "/f", r.IntN(5))
				_, there := has[a]
				switch op := r.IntN(6); {
				case op < 3:
					has[a] = fmt.Sprint("data ", i)
					p.write(a, has[a])
				case op == 3 && there && a != b:
					p.rename(a, b)
					has[b] = has[a]
					delete(has, a)
				case op == 4 && there:
					p.remove(a)
					delete(has, a)
				case there:
					if got, err := p.tryRead(a); err != nil || got != has[a] {
						t.Errorf("%s: %q %v, not %q", a, got, err, has[a])
					}
				}
				time.Sleep(time.Duration(r.IntN(4)) * time.Millisecond)
			}
		})
	}
	wg.Wait()
	p.settle()
	all := map[string]string{}
	for _, m := range want {
		for k, data := range m {
			all[k] = data
		}
	}
	p.device(all)
	if n := p.told(); len(n) != 0 {
		t.Fatal(n)
	}
}
