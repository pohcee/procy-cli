package vfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/program"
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

func (p *computer) has(data string) bool {
	return slices.ContainsFunc(p.s.Storage.Names(), func(name string) bool {
		d, _ := p.s.Storage.Read(name)
		return strings.Contains(d, data)
	})
}

func (p *computer) until(what string, ok func() bool) {
	p.t.Helper()
	for limit := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(limit) {
			p.t.Fatalf("never: %s; %v", what, device(p.s))
		}
	}
}

// writeAs has a program replace a file's contents. The handle stays open.
func (p *computer) writeAs(program, name, data string) *Handle {
	p.t.Helper()
	ctx := As(p.ctx(), program)
	h, err := p.dir(name).Create(ctx, name, Mode{Cut: true})
	p.must(err)
	_, err = h.WriteAt(ctx, []byte(data), 0)
	p.must(err)
	return h
}

func (p *computer) readAs(program, name string) string {
	p.t.Helper()
	ctx := As(p.ctx(), program)
	h, err := p.node(name).Open(ctx, Mode{})
	p.must(err)
	defer h.Close()
	b := make([]byte, 100)
	n, _ := h.ReadAt(ctx, b, 0)
	return string(b[:n])
}

// renameAsA is a rename by the program a.
func (p *computer) renameAsA(from, to string) {
	p.t.Helper()
	p.must(p.v.Root().Rename(As(p.ctx(), "a"), from, p.v.Root(), to, true))
}

// The program a has read v1. Somebody else saves another version, which b has read, and is changing. The changes of b
// don't make the version known to a.
func TestRenameOverChangesOfWhoKnows(t *testing.T) {
	for _, way := range []string{"nobody changes it", "new file saved before", "new file unsaved", "backup"} {
		t.Run(way, func(t *testing.T) {
			s := fakeserver.New(t)
			s.Storage.Write("doc", "v1")
			p := newComputer(t, s, "pc", func(o *Options) { o.Cache.IdleAfter = time.Hour })
			p.readAs("a", "doc")
			s.Storage.Write("doc", "colleague")
			p.v.stale("doc")
			p.readAs("b", "doc")
			if way == "new file saved before" || way == "nobody changes it" {
				p.writeAs("a", "doc.tmp", "from a").Close()
				p.settle()
			}
			var h *Handle
			theirs := "colleague"
			if way != "nobody changes it" {
				h = p.writeAs("b", "doc", "colleague and b")
			}
			switch way {
			case "backup":
				p.renameAsA("doc", "doc~")
				p.writeAs("a", "doc", "from a").Close()
				p.must(p.v.Root().Remove(As(p.ctx(), "a"), "doc~"))
			case "new file unsaved":
				p.writeAs("a", "doc.tmp", "from a").Close()
				p.renameAsA("doc.tmp", "doc")
			default:
				p.renameAsA("doc.tmp", "doc")
			}
			if h != nil {
				theirs = "colleague and b, and more"
				_, err := h.WriteAt(As(p.ctx(), "b"), []byte(theirs), 0)
				p.must(err)
				p.must(h.Sync())
				h.Close()
			}
			p.settle()
			if way == "backup" {
				p.device(map[string]string{"doc": "from a", "doc (other version": theirs})
				p.tells(cache.NoticeOther)
			} else {
				p.device(map[string]string{"doc": theirs, "doc (conflict": "from a"})
				p.tells(cache.NoticeConflict)
			}
		})
	}
}

// Somebody merges by hand in the conflict copy, when the editor saves once more with a new file.
func TestRenameBesideSparesChangesOfTheCopy(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.IdleAfter = time.Hour })
	p.readAs("a", "doc")
	s.Storage.Write("doc", "colleague")
	p.v.stale("doc")
	save := func(data string) {
		p.writeAs("a", "doc.tmp", data).Close()
		p.until("saved", func() bool { _, changed := p.v.c.Changed("doc.tmp"); return !changed })
		p.renameAsA("doc.tmp", "doc")
	}
	save("ours 1")
	p.settle()
	p.device(map[string]string{"doc": "colleague", "doc (conflict": "ours 1"})
	p.mu.Lock()
	copied := p.notices[0].Copy
	p.mu.Unlock()
	p.readAs("b", copied)
	h := p.writeAs("b", copied, "MERGED BY HAND")
	p.must(h.Sync())
	save("ours 2")
	h.Close()
	p.settle()
	if got, _ := s.Storage.Read(copied); got != "MERGED BY HAND" || !p.has("colleague") || !p.has("ours 2") {
		t.Fatal(device(s), p.told())
	}
	p.tells(cache.NoticeConflict, cache.NoticeConflict)
}

// Somebody else saves between our look at the file and the rename over it.
func TestSavedWhileItIsReplaced(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", nil)
	p.read("doc")
	p.write("doc.tmp", "mine")
	p.settle()
	var once sync.Once
	s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if at == fakeserver.Asked && r.Op == "rename" {
			once.Do(func() { s.Storage.Write("doc", "colleague's long work") })
		}
		return nil
	})
	p.rename("doc.tmp", "doc")
	p.settle()
	p.device(bothKept)
	p.tells(cache.NoticeConflict)
}

// The changes of b wait, as the file is in use on the device, while the file that a saves over it goes to a conflict
// copy. Then b goes on with the file.
func TestGoOnAfterAnotherSavedBeside(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.IdleAfter = time.Hour })
	p.readAs("a", "doc")
	s.Storage.Write("doc", "colleague")
	p.v.stale("doc")
	p.readAs("b", "doc")
	var free atomic.Bool
	s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if at == fakeserver.Asked && r.Op == "put" && r.Path == "doc" && r.Expect.Size == 9 && !free.Load() {
			return &fakeserver.Failure{Code: "in_use"}
		}
		return nil
	})
	p.writeAs("b", "doc", "colleague and b").Close()
	p.writeAs("a", "doc.tmp", "from a").Close()
	p.renameAsA("doc.tmp", "doc")
	p.until("saved beside", func() bool { _, n := p.v.c.CopyOf("doc"); return n != nil })
	if got := p.readAs("b", "doc"); got != "colleague and b" {
		t.Errorf("b doesn't see its own changes but %q", got)
	}
	b := As(p.ctx(), "b")
	h, err := p.node("doc").Open(b, Mode{Write: true})
	p.must(err)
	_, _ = h.ReadAt(b, make([]byte, 100), 0)
	free.Store(true)
	p.until("saved", func() bool { _, changed := p.v.c.Changed("doc"); return p.has("colleague and b") && !changed })
	_, err = h.WriteAt(b, []byte("NEW WORK "), 0)
	p.must(err)
	p.must(h.Sync())
	h.Close()
	p.settle()
	p.device(map[string]string{"doc": "NEW WORK  and b", "doc (conflict": "from a"})
}

// The device keeps the old file for one that is replaced itself before it is saved.
func TestBackupGoesWithAnotherFile(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.IdleAfter = time.Hour; o.Fresh = time.Millisecond })
	p.read("doc")
	p.write("tmp", "v3")
	p.settle()
	p.rename("doc", "doc~")
	h := p.create("doc", Mode{Cut: true})
	_, err := h.WriteAt(p.ctx(), []byte("v2"), 0)
	p.must(err)
	p.remove("doc~")
	p.rename("tmp", "doc")
	h.Close()
	p.settle()
	p.device(map[string]string{"doc": "v3"})
	p.tells()
}

// A save ends while the device is asked what the file is. The answer doesn't count then.
func TestOpenedWithAnOldAnswer(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "one")
	p := newComputer(t, s, "pc", nil)
	p.write("doc", "two")
	p.settle()
	h, err := p.node("doc").Open(p.ctx(), Mode{Write: true})
	p.must(err)
	asked, on := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if at == fakeserver.Done && r.Op == "stat" && r.Path == "doc" {
			once.Do(func() { close(asked); <-on })
		}
		return nil
	})
	n := p.node("doc")
	p.v.mu.Lock()
	n.at = time.Time{}
	p.v.mu.Unlock()
	opened := make(chan *Handle, 1)
	go func() {
		h, err := n.Open(p.ctx(), Mode{Write: true, Cut: true})
		if err != nil {
			t.Error(err)
		}
		opened <- h
	}()
	<-asked
	_, err = h.WriteAt(p.ctx(), []byte("three"), 0)
	p.must(err)
	h.Close()
	p.until("saved", func() bool { _, changed := p.v.c.Changed("doc"); return !changed })
	close(on)
	h = <-opened
	_, err = h.WriteAt(p.ctx(), []byte("four"), 0)
	p.must(err)
	h.Close()
	p.settle()
	p.device(map[string]string{"doc": "four"})
	p.write("doc", "five") // else this goes to a conflict copy
	p.settle()
	p.device(map[string]string{"doc": "five"})
	p.tells()
}

// The file that a program has deleted, and that the device keeps for a while, is changed there when another one gets its
// name.
func TestDeletedFileIsChangedWhileItIsReplaced(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour })
	p.read("doc")
	p.write("tmp", "ours")
	p.settle()
	p.rename("doc", "doc~")
	p.write("doc", "v2")
	p.remove("doc~")
	s.Storage.Write("doc~", "theirs")
	p.rename("tmp", "doc~")
	p.settle()
	p.device(map[string]string{"doc": "v2", "doc~": "theirs", "doc~ (conflict": "ours"})
	p.tells(cache.NoticeConflict)
}

// After a save to the conflict copy, the file looks as the device has it.
func TestLooksAsOnTheDevice(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", nil)
	p.read("doc")
	s.Storage.Write("doc", "colleague's long work")
	for i := range 3 {
		ways["new file over the old"](p, "doc", fmt.Sprint("ours ", i))
		p.settle()
		if a := p.node("doc").Attr(); a.Size != 21 {
			t.Fatalf("after save %d: %+v", i, a)
		}
		if got := p.read("doc"); got != "colleague's long work" {
			t.Fatalf("%q", got)
		}
	}
	p.tells(cache.NoticeConflict)
}

// A change of case is no replacement, also where both names are the same file.
func TestOnlyTheCaseChanges(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.FoldCase = true
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", nil)
	p.read("doc")
	p.rename("doc", "Doc")
	p.device(map[string]string{"Doc": "v1"})
	for _, r := range s.Requests() {
		if r.Op == "rename" && r.Expect != nil {
			t.Fatalf("%+v", r.Expect)
		}
	}
	p.tells()
}

// The copy is changed here just when a new file takes its place on the device.
func TestCopyIsChangedWhileItIsReplaced(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	p := newComputer(t, s, "pc", func(o *Options) { o.Cache.IdleAfter = time.Hour })
	p.read("doc")
	s.Storage.Write("doc", "colleague")
	p.write("doc", "ours 1")
	p.settle()
	p.mu.Lock()
	copied := p.notices[0].Copy
	p.mu.Unlock()
	p.read(copied)
	p.write("tmp", "ours 2")
	p.settle()
	var h *Handle
	s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if at == fakeserver.Asked && r.Op == "rename" && r.To == copied && h == nil {
			h = p.writeAs("", copied, "MERGED BY HAND")
		}
		return nil
	})
	p.rename("tmp", "doc")
	if h == nil {
		t.Fatal("the copy wasn't replaced")
	}
	p.must(h.Sync())
	h.Close()
	p.settle()
	if !p.has("MERGED BY HAND") || !p.has("ours 2") || !p.has("colleague") {
		t.Fatal(s.Storage.Names(), device(s), p.told())
	}
}

// A program saves in place, and then once more with a backup. What it deletes with that are only its own older changes.
func TestNoCopyOfWhatAProgramReplacedItself(t *testing.T) {
	for _, known := range []bool{true, false} {
		for way, save := range ways {
			if strings.Contains(way, "saved before") { // then the first save has its copy already
				continue
			}
			t.Run(fmt.Sprint(way, known), func(t *testing.T) {
				s := fakeserver.New(t)
				s.Storage.Write("doc", "v1")
				p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour })
				p.by = "editor"
				p.read("doc")
				s.Storage.Write("doc", "theirs")
				p.v.stale("doc")
				p.readAs("indexer", "doc")
				if known {
					p.read("doc")
				}
				p.write("doc", "superseded")
				save(p, "doc", "mine")
				p.settle()
				want := 2
				if known {
					want = 1
				}
				if len(s.Storage.Names()) != want || !p.has("mine") || !known && !p.has("theirs") || len(p.told()) != want-1 {
					t.Fatal(device(s), s.Storage.Names(), p.told())
				}
			})
		}
	}
}

// Word moves the old file aside. Before its new one is on the device, a colleague saves: ours goes to a conflict copy.
// Later another program here edits the colleague's file, and then word saves again. It has never seen that file.
func TestAnotherProgramEditsAfterAConflict(t *testing.T) {
	for _, first := range []string{"backup", "old one aside"} {
		for _, again := range wayNames[2:] {
			t.Run(first+", "+again, func(t *testing.T) {
				s := fakeserver.New(t)
				s.Storage.Write("doc", "v1")
				p := newComputer(t, s, "pc", nil)
				p.by = "word"
				p.read("doc")
				ways[first](p, "doc", "ours 1")
				s.Storage.Write("doc", "colleague")
				p.v.stale("doc")
				p.settle()
				p.by = "other"
				got := p.read("doc")
				h, err := p.node("doc").Open(p.ctx(), Mode{Write: true})
				p.must(err)
				_, err = h.WriteAt(p.ctx(), []byte(" and more"), int64(len(got)))
				p.must(err)
				h.Close()
				p.settle()
				p.by = "word"
				ways[again](p, "doc", "ours 2")
				p.settle()
				if !p.has("colleague and more") || !p.has("ours 2") {
					t.Fatalf("lost: %v; told %v", device(s), p.told())
				}
			})
		}
	}
}

// A file of ours isn't on the device yet, and a colleague saves one under its name. We save again, as word does. With
// conflict there was one shortly before; without it, the file is new.
func TestColleagueSavesBeforeOurFirstSaveIsThere(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprint("conflict ", conflict), func(t *testing.T) {
			s := fakeserver.New(t)
			p := newComputer(t, s, "pc", nil)
			p.by = "word"
			if conflict {
				s.Storage.Write("doc", "v1")
				p.v.stale("doc")
				p.read("doc")
				s.Storage.Write("doc", "colleague 1")
				p.v.stale("doc")
				ways["old one aside"](p, "doc", "ours 1")
			} else {
				p.write("doc", "ours 1")
			}
			s.Storage.Write("doc", "colleague 2")
			p.v.stale("doc")
			ways["old one aside"](p, "doc", "ours 2")
			p.settle()
			if !p.has("colleague 2") || !p.has("ours 2") {
				t.Fatalf("lost: %v; told %v", device(s), p.told())
			}
		})
	}
}

// A program here deletes the file, or moves it away, and a colleague makes another one. That isn't what comes next for
// the program, even after others here have worked on it.
func TestColleagueMakesTheFileAgain(t *testing.T) {
	for _, how := range []string{"deleted", "moved away", "moved away, then a restart"} {
		t.Run(how, func(t *testing.T) {
			s := fakeserver.New(t)
			s.Storage.Write("doc", "v1")
			dir := t.TempDir()
			same := func(o *Options) { o.Cache.Dir = dir }
			p := newComputer(t, s, "pc", same)
			p.by = program.ID(os.Getpid()) // which still runs after the restart
			p.read("doc")
			if how == "deleted" {
				p.remove("doc")
			} else {
				p.rename("doc", "before")
			}
			s.Storage.Write("doc", "colleague")
			p.v.stale("doc")
			if how == "moved away, then a restart" {
				p.v.Close()
				by := p.by
				p = newComputer(t, s, "pc", same)
				p.by = by
			} else {
				p.readAs("other", "doc")
				p.writeAs("other", "doc", "colleague and other").Close()
				p.settle()
			}
			ways["new file over the old"](p, "doc", "ours")
			p.settle()
			if !p.has("colleague") || !p.has("ours") {
				t.Fatalf("lost: %v", device(s))
			}
			p.tells(cache.NoticeConflict)
		})
	}
}

// A file gets a name that seems to be free, but a colleague has just used it. The program hears of no error, as it has
// asked to replace what is there.
func TestRenameToANameJustTaken(t *testing.T) {
	for _, saved := range []bool{true, false} {
		t.Run(fmt.Sprint("saved ", saved), func(t *testing.T) {
			s := fakeserver.New(t)
			p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour })
			p.write("tmp", "mine")
			if saved {
				p.settle()
			}
			p.names("")
			s.Storage.Write("doc", "colleague's long work")
			p.rename("tmp", "doc")
			p.settle()
			p.device(bothKept)
			p.tells(cache.NoticeConflict)
		})
	}
}

// A save arrives without an answer, and the file gets another name. What it has left under the old one is nobody else's.
func TestNameOfASaveWithoutAnswerIsUsedAgain(t *testing.T) {
	for i := range 4 {
		saved, listed := i < 2, i%2 == 0
		t.Run(fmt.Sprint("saved ", saved, ", listed ", listed), func(t *testing.T) {
			s := fakeserver.New(t)
			p := newComputer(t, s, "pc", nil)
			p.write("tmp", "second")
			p.settle()
			var arrived atomic.Bool
			s.Hook(func(at fakeserver.Point, r *fakeserver.Request, _ int64) error {
				if r.Op == "put" && r.Path == "doc" && at == fakeserver.Done && arrived.CompareAndSwap(false, true) {
					return fakeserver.ErrSilent
				}
				return nil
			})
			p.write("doc", "first")
			p.until("arrived", arrived.Load)
			release := p.v.c.Hold("doc")
			p.v.c.Rename("doc", "doc.old", cache.Renamed{By: []string{""}}) // as if the server didn't have it yet
			if !listed {
				p.v.mu.Lock()
				p.v.root.drop(p.v.at("doc"))
				p.v.mu.Unlock()
			}
			from := "tmp"
			if !saved {
				from = "tmp2"
				p.write(from, "second")
			}
			p.rename(from, "doc")
			release()
			p.settle()
			want := map[string]string{"doc": "second", "doc.old": "first"}
			if !saved {
				want["tmp"] = "second"
			}
			p.device(want)
			p.tells()
		})
	}
}

// The file that a colleague makes while ours isn't saved yet shows in the folder before our next one gets the name.
func TestColleaguesFileShowsBetweenOurSaves(t *testing.T) {
	for _, how := range []string{"moved away", "deleted"} {
		t.Run(how, func(t *testing.T) {
			s := fakeserver.New(t)
			p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour; o.Fresh = time.Millisecond })
			p.by = "word"
			p.write("doc", "ours 1")
			p.write("tmp", "mine")
			s.Storage.Write("doc", "colleague's long work")
			if how == "deleted" {
				p.remove("doc")
			} else {
				p.rename("doc", "before")
			}
			p.until("listed", func() bool { return slices.Contains(p.names(""), "doc") })
			p.rename("tmp", "doc")
			if how != "deleted" {
				p.remove("before")
			}
			p.settle()
			p.device(bothKept)
			p.tells(cache.NoticeConflict)
		})
	}
}

// What went to a conflict copy is still known after the drive was mapped again, and the program started again.
func TestConflictThenARestart(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("doc", "v1")
	dir := t.TempDir()
	same := func(o *Options) { o.Cache.Dir = dir }
	p := newComputer(t, s, "pc", same)
	p.by = "word, which has ended"
	p.read("doc")
	ways["backup"](p, "doc", "ours 1")
	s.Storage.Write("doc", "colleague's long work")
	p.settle()
	p.v.Close()
	p = newComputer(t, s, "pc", same)
	p.by = "word again"
	ways["new file over the old"](p, "doc", "mine")
	p.settle()
	p.device(bothKept)
}

// Two programs change a new file before it is saved. What the first one knows of it counts as well, not only the last one.
func TestTwoProgramsChangeANewFile(t *testing.T) {
	for _, way := range wayNames {
		t.Run(way, func(t *testing.T) {
			s := fakeserver.New(t)
			p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour })
			change := func(data string) {
				h, err := p.node("doc").Open(As(p.ctx(), "b"), Mode{Write: true})
				p.must(err)
				_, err = h.ReadAt(p.ctx(), make([]byte, 100), 0)
				if err != nil && !errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
				_, err = h.WriteAt(As(p.ctx(), "b"), []byte(data), 0)
				p.must(err)
				h.Close()
				p.settle()
			}
			p.writeAs("a", "doc", "from a").Close()
			change("from a and b")
			s.Storage.Write("doc", "colleague")
			p.v.stale("doc")
			change("colleague and b")
			p.by = "a"
			ways[way](p, "doc", "more from a")
			p.settle()
			if !p.has("colleague and b") || !p.has("more from a") {
				t.Fatal(device(s))
			}
		})
	}
}

// The file of which our changes aren't saved yet is deleted on the device, perhaps by a program here that wrote it again.
func TestRenameUnsavedFileDeletedOnTheDevice(t *testing.T) {
	for _, taken := range []bool{false, true} {
		t.Run(fmt.Sprint("name taken ", taken), func(t *testing.T) {
			s := fakeserver.New(t)
			s.Storage.Write("a", "old")
			want := map[string]string{"b": "new"}
			if taken {
				s.Storage.Write("b", "old b")
			}
			p := newComputer(t, s, "pc", func(o *Options) { o.Cache.SaveAfter = time.Hour })
			p.read("a")
			p.write("a", "new")
			s.Storage.Delete("a")
			p.rename("a", "b")
			if got := p.read("b"); got != "new" {
				t.Fatalf("%q", got)
			}
			p.settle()
			p.device(want)
			p.tells()
		})
	}
}
