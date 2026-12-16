package vfs

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

var bothKept = map[string]string{"doc": "colleague's long work", "doc (conflict": "mine"}

func (p *computer) node(name string) *Node {
	p.t.Helper()
	n, err := p.v.Lookup(p.ctx(), name)
	p.must(err)
	return n
}

func (p *computer) tells(kinds ...string) {
	p.t.Helper()
	if got := p.told(); !slices.Equal(got, kinds) {
		p.t.Fatalf("told %v, not %v", got, kinds)
	}
}

// The answer to touch is the file as it is now. It isn't the one that was read if somebody else changed it.
func TestTouchHidesNoChange(t *testing.T) { touchHidesNoChange(t) }

func TestTouchHidesNoChangeWithACoarseClock(t *testing.T) {
	coarseClock(t)
	touchHidesNoChange(t)
}

func touchHidesNoChange(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", nil)
	p.read("doc")
	s.Storage.Write("doc", "colleague's long work")
	p.must(p.node("doc").SetTime(p.ctx(), time.Now()))
	if got := p.read("doc"); got != "colleague's long work" {
		t.Fatalf("%q", got)
	}
	p.write("doc", "mine")
	p.settle()
	p.device(bothKept)
	p.tells(cache.NoticeConflict)
}

// What an open file is asked acts on that file, also when its name belongs to another one by now, or to none.
func TestTruncateOfAReplacedFile(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "old")
	p := newComputer(t, s, "pc", nil)
	k := p.node("doc")
	h, err := k.Open(p.ctx(), Mode{Write: true})
	p.must(err)
	p.write("tmp", "the new contents")
	p.rename("tmp", "doc")
	p.settle()
	p.must(k.Truncate(p.ctx(), 0))
	p.must(k.SetTime(p.ctx(), time.Unix(1, 0)))
	h.Close()
	p.settle()
	p.device(map[string]string{"doc": "the new contents"})
	if a := p.node("doc").Attr(); a.ModTime.Unix() == 1 {
		t.Fatal("the new file has the time")
	}
	if err := k.Truncate(p.ctx(), 0); Errno(err) != syscall.ESTALE {
		t.Fatal(err)
	}
}

func TestTruncateOfADeletedFile(t *testing.T) {
	s := fakeserver.New(t)
	p := newComputer(t, s, "pc", nil)
	h := p.create("tmpfile", Mode{})
	p.remove("tmpfile")
	p.must(h.Node().Truncate(p.ctx(), 10))
	if n := h.Info().Size; n != 10 {
		t.Fatal(n)
	}
	_, err := h.WriteAt(p.ctx(), []byte("0123456789ab"), 0)
	p.must(err)
	if n := h.Node().Attr().Size; n != 12 {
		t.Fatal(n)
	}
	h.Close()
	p.settle()
	p.device(map[string]string{})
}

func TestNotEmptyAfterTheFirstSave(t *testing.T) {
	s := fakeserver.New(t)
	in, goOn := make(chan struct{}, 1), make(chan struct{})
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = 10 * time.Millisecond })
	first := true
	s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if r.Op == "put" && at == fakeserver.Received && first {
			first = false
			_ = p.node("new").SetTime(p.ctx(), time.Unix(1700000000, 0))
		}
		if r.Op == "set_time" && at == fakeserver.Asked {
			in <- struct{}{}
			<-goOn
		}
		return nil
	})
	p.write("new", "all the contents")
	<-in
	size, got := p.node("new").Attr().Size, p.read("new")
	close(goOn)
	if size != 16 || got != "all the contents" {
		t.Fatalf("%d %q", size, got)
	}
	p.settle()
}

// An indexer, or a virus scanner, has read the newer version. The editor hasn't.
func TestAnotherProgramReadIt(t *testing.T) {
	for way, save := range ways {
		t.Run(way, func(t *testing.T) {
			s := fakeserver.New(t)
			s.Storage.Write("doc", "v1")
			p := newComputer(t, s, "pc", nil)
			p.read("doc")
			s.Storage.Write("doc", "colleague's long work")
			p.v.stale("doc")
			p.read("doc")
			save(p, "doc", "mine")
			p.settle()
			if got := device(s); len(got) != 2 {
				t.Fatal(got)
			}
			have := []string{}
			for _, data := range device(s) {
				have = append(have, data)
			}
			if !slices.Contains(have, "colleague's long work") || !slices.Contains(have, "mine") || len(p.told()) != 1 {
				t.Fatal(device(s), p.told())
			}
		})
	}
}

// A handle of the old version never changes a part of the new one.
func TestHandleOfAnOldVersion(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "AAAAAAAAAA")
	p := newComputer(t, s, "pc", nil)
	h, err := p.node("doc").Open(p.ctx(), Mode{Write: true})
	p.must(err)
	_, _ = h.ReadAt(p.ctx(), make([]byte, 10), 0)
	s.Storage.Write("doc", "BBBBBBBBBBBBBBB")
	p.v.stale("doc")
	p.read("doc")
	if _, err = h.WriteAt(p.ctx(), []byte("aaaaa"), 0); !errors.Is(err, syscall.ESTALE) {
		t.Error(err)
	}
	if err := h.Truncate(p.ctx(), 0); !errors.Is(err, syscall.ESTALE) {
		t.Error(err)
	}
	h.Close()
	p.settle()
	p.device(map[string]string{"doc": "BBBBBBBBBBBBBBB"})
}

// The old file stays on the device until the new one is there.
func TestBackupStaysUntilTheSave(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour; o.Fresh = time.Millisecond })
	p.read("doc")
	for i := range 3 {
		p.rename("doc", "doc~")
		p.write("doc", fmt.Sprint("v", i+2))
		p.remove("doc~")
		time.Sleep(2 * time.Millisecond)
		if got := p.names(""); !slices.Equal(got, []string{"doc"}) {
			t.Fatal(got)
		}
		p.device(map[string]string{"doc~": "v1"})
	}
	p.settle()
	p.device(map[string]string{"doc": "v4"})
	p.tells()
}

func TestReadBeforeTheDriveWasMappedAgain(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	dir := t.TempDir()
	same := func(o *Options) { o.Cache.Dir = dir }
	p := newComputer(t, s, "pc", same)
	p.read("doc")
	p.v.Close()
	s.Storage.Write("doc", "colleague's long work")
	p = newComputer(t, s, "pc", same)
	p.write("doc", "mine")
	p.settle()
	p.device(bothKept)
	p.tells(cache.NoticeConflict)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

// A change stops the save of the one before, which may have begun to rewrite the file on the device.
func TestChangeWhileRewriting(t *testing.T) {
	s := fakeserver.New(t)
	s.InPlace = true
	s.Storage.Write("f", "one")
	p := newComputer(t, s, "pc", nil)
	p.read("f")
	began, on := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.Hook(func(at fakeserver.Point, _ *fakeserver.Request, _ int64) error {
		if at == fakeserver.Data {
			once.Do(func() { close(began); <-on })
		}
		return nil
	})
	p.write("f", strings.Repeat("two", 1<<20))
	<-began
	time.AfterFunc(50*time.Millisecond, func() { close(on) })
	p.write("f", "three")
	p.settle()
	p.device(map[string]string{"f": "three"})
	if n := p.told(); len(n) != 0 {
		t.Fatal(n)
	}
}

func TestFolderOverOneWithUnsavedFiles(t *testing.T) {
	s := fakeserver.New(t)
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour })
	for _, name := range []string{"a", "b"} {
		_, err := p.v.Root().Mkdir(p.ctx(), name)
		p.must(err)
	}
	p.write("b/f", "not saved yet")
	if err := p.v.Root().Rename(p.ctx(), "a", p.v.Root(), "b", true); Errno(err) != syscall.ENOTEMPTY {
		t.Fatal(err)
	}
	if err := p.v.Root().Remove(p.ctx(), "b"); Errno(err) != syscall.ENOTEMPTY {
		t.Fatal(err)
	}
	if got := p.read("b/f"); got != "not saved yet" {
		t.Fatal(got)
	}
}

// A file is opened in the moment in which its save ends. It must not be taken for the one that it was before.
func TestOpenedWhileASaveEnds(t *testing.T) {
	s := fakeserver.New(t)
	p := newComputer(t, s, "pc", nil)
	for i := range 300 {
		name, data := fmt.Sprint("f", i), fmt.Sprint("data ", i)
		p.write(name, data)
		n := p.node(name)
		for begin := time.Now(); ; {
			_, changed := p.v.c.Changed(name)
			if a := n.Attr(); a.Size != int64(len(data)) {
				t.Fatalf("%s: %+v", name, a)
			}
			if got := p.read(name); got != data {
				t.Fatalf("%s: %q", name, got)
			}
			if !changed {
				break
			}
			if time.Since(begin) > 10*time.Second {
				t.Fatal("not saved")
			}
		}
	}
	if n := p.told(); len(n) != 0 {
		t.Fatal(n)
	}
}

// A save arrives, but not its answer. Then the file gets another name there, and is written again.
func TestRenamedAfterASaveWithoutAnswer(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("a", "old")
	p := newComputer(t, s, "pc", nil)
	p.read("a")
	hit := s.Once(fakeserver.Done, "put", fakeserver.ErrSilent)
	p.write("a", "first")
	<-hit
	p.rename("a", "b")
	p.write("b", "second")
	p.settle()
	p.device(map[string]string{"b": "second"})
	if n := p.told(); len(n) != 0 {
		t.Fatal(n)
	}
}
