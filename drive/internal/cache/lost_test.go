package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

func (w *world) notes() string {
	w.t.Helper()
	all, _ := filepath.Glob(filepath.Join(w.dir, "files", "*.json"))
	if len(all) != 1 {
		w.t.Fatal(all)
	}
	return all[0]
}

// It doesn't matter how many other files were read since, nor how long ago it was: there is no such limit.
func TestReadManyFilesAgo(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("doc", "v1")
	w.read("doc")
	w.c.mu.Lock()
	for i := range 30000 {
		w.c.saw(fmt.Sprint("f", i), Version{1, 1}, "")
	}
	w.c.mu.Unlock()
	w.s.Storage.Write("doc", "colleague")
	w.write("doc", "mine")
	w.settle()
	w.device(map[string]string{"doc": "colleague", "doc (conflict": "mine"})
}

// After a power cut the notes may be older than the contents. These are kept then.
func TestPowerCut(t *testing.T) {
	for _, known := range []bool{true, false} {
		w := newWorld(t, func(o *Options) { o.SaveAfter = time.Hour })
		var before []byte
		if known {
			w.s.Storage.Write("doc", "v1 v1")
			w.read("doc")
			before, _ = os.ReadFile(w.notes())
		}
		h := w.open("doc", true)
		w.put(h, 0, "MY SAVE")
		must(t, h.Sync())
		h.Close()
		if known {
			must(t, os.WriteFile(w.notes(), before, 0o600)) //nolint:gosec // G703: a test
		} else {
			must(t, os.Remove(w.notes()))
		}
		w.crash()
		n := w.told()
		if len(n) != 1 || n[0].Kind != NoticeLost {
			t.Fatalf("%v: %+v", known, n)
		}
		if b, _ := os.ReadFile(n[0].Copy); string(b) != "MY SAVE" {
			t.Fatalf("%q", b)
		}
	}
}

func TestCrashWhileReading(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("film.mp4", "film")
	h := w.open("film.mp4", false)
	w.readAll(h)
	w.crash()
	if n := w.told(); len(n) != 0 || Left(w.dir) != 0 {
		t.Fatalf("%+v", n)
	}
	if left, _ := filepath.Glob(filepath.Join(w.dir, "*", "*.data")); len(left) != 0 {
		t.Fatal(left)
	}
}

// A new file that was perhaps half written is told, though it has its own name.
func TestHalfOfANewFile(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
	h := w.open("big.iso", true)
	w.put(h, 0, "only half")
	w.crash()
	w.settle()
	w.device(map[string]string{"big.iso": "only half"})
	if n := w.told(); len(n) != 1 || n[0].Kind != NoticeRecovered || n[0].Path != "big.iso" {
		t.Fatalf("%+v", n)
	}
}

// noNotes lets no notes be written, as on a full disk.
func (w *world) noNotes(file string) (again func()) {
	w.t.Helper()
	w.c.mu.Lock()
	items := w.c.all()
	w.c.mu.Unlock()
	for _, it := range items { // one may be writing them now
		it.mu.Lock()
		defer it.mu.Unlock()
	}
	must(w.t, os.Mkdir(file+".new", 0o700))
	return func() { must(w.t, os.Remove(file+".new")) }
}

// What is written to a file while it is made safe isn't safe yet, so the notes must not say it.
func TestChangedWhileItSettles(t *testing.T) {
	for _, change := range []string{"", "contents", "time", "closed"} {
		t.Run(change, func(t *testing.T) {
			w := newWorld(t, nil)
			w.s.Down(true)
			h, err := w.c.Open("doc", nil, true, "")
			must(t, err)
			w.put(h, 0, "one")
			it := h.it
			j := &job{done: make(chan struct{}), now: make(chan struct{})}
			j.ctx, j.cancel = context.WithCancel(t.Context())
			it.mu.Lock()
			it.job = j
			it.mu.Unlock()
			go func() { // as that of queue
				<-j.ctx.Done()
				it.mu.Lock()
				it.job = nil
				close(j.done)
				it.mu.Unlock()
			}()
			s := &settling{it: it, j: j, done: make(chan struct{})}
			s.flush()
			if s.tmp == "" || s.err != nil {
				t.Fatal(s.err)
			}
			must(t, syncDisk(s.tmp))
			open := false
			switch change {
			case "contents":
				w.put(h, 0, "two")
				open = true
			case "time":
				h.SetTime(1e18)
			case "closed":
				must(t, h.Sync())
			}
			s.finish(nil)
			must(t, s.err)
			i, err := readInfo(it.meta)
			must(t, err)
			if i.Open != open || change == "time" && i.ModTime != 1e18 {
				t.Fatalf("%+v", i)
			}
			if _, err := os.Stat(it.meta + ".next"); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			j.cancel()
			<-j.done
			h.Close()
		})
	}
}

func TestSavingNeedsNoSpace(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.SaveAfter = 200 * time.Millisecond })
	w.write("doc", "complete contents")
	again := w.noNotes(w.notes())
	defer again()
	w.settle()
	w.device(map[string]string{"doc": "complete contents"})
}

// A change that can't be noted fails, and what was saved before it goes on to the device.
func TestFailedChangeLeavesTheSave(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.SaveAfter = 300 * time.Millisecond })
	w.write("doc", "first save")
	must(t, w.c.Sync("doc")) // else the notes say already that it is being written
	again := w.noNotes(w.notes())
	h, err := w.c.Open("doc", nil, true, "")
	must(t, err)
	if _, err := h.WriteAt(t.Context(), []byte("x"), 3); err == nil {
		t.Fatal(err)
	}
	h.Close()
	again()
	for limit := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got, _ := w.s.Storage.Read("doc"); got == "first save" {
			return
		}
		if time.Now().After(limit) {
			t.Fatalf("%+v", w.c.Pending())
		}
	}
}

// on tells whether some file on the device contains this.
func (w *world) on(data string) bool {
	for _, name := range w.s.Storage.Names() {
		if d, _ := w.s.Storage.Read(name); strings.Contains(d, data) {
			return true
		}
	}
	return false
}

func (w *world) until(what string, ok func() bool) {
	w.t.Helper()
	for limit := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(limit) {
			w.t.Fatal("never: " + what)
		}
	}
}

// conflict has the program writer save "ours 1" to a conflict copy, and returns its name.
func (w *world) conflict() string {
	w.t.Helper()
	w.change("v1")
	w.as("writer", func() { w.read("doc") })
	w.change("theirs")
	w.as("writer", func() { w.write("doc", "ours 1") })
	w.settle()
	w.device(map[string]string{"doc": "theirs", "doc (conflict": "ours 1"})
	return w.told()[0].Copy
}

// A program has the conflict copy open to work on it. The next save of the other one must not take its file away.
func TestOpenCopyIsSpared(t *testing.T) {
	w := newWorld(t, nil)
	copied := w.conflict()
	w.by = "editor"
	h := w.open(copied, true)
	w.readAll(h)
	w.as("writer", func() { w.write("doc", "ours 2") })
	w.settle()
	w.put(h, 0, "EDITED BY HAND")
	must(t, h.Sync())
	h.Close()
	w.settle()
	if got, _ := w.s.Storage.Read(copied); got != "EDITED BY HAND" || !w.on("ours 2") || !w.on("theirs") {
		t.Fatal(w.s.Storage.Names())
	}
	if n := w.told(); len(n) != 2 || n[1].Kind != NoticeConflict || n[1].Copy == copied {
		t.Fatalf("%+v", n)
	}
}

// The same with changes that aren't saved yet, and the other program keeps its file open.
func TestOneCopyForEachOfTwoWriters(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
	copied := w.conflict()
	w.by = "editor"
	e := w.open(copied, true)
	w.put(e, 0, "EDITED")
	w.by = "writer"
	h := w.open("doc", true)
	must(t, h.Truncate(t.Context(), 0))
	w.put(h, 0, "ours 2")
	h.it.mu.Lock()
	h.it.queue(0) // as after IdleAfter
	h.it.mu.Unlock()
	w.until("saved", func() bool { return w.on("ours 2") && !h.it.changed() })
	w.put(h, 0, "ours 3, long work")
	must(t, h.Sync())
	h.Close()
	e.Close()
	w.settle()
	if !w.on("ours 3, long work") || !w.on("EDITED") || !w.on("theirs") {
		t.Fatal(w.s.Storage.Names())
	}
}

// Nobody can tell whether a file that was found after a crash is whole. So it doesn't replace the copy either.
func TestHalfFileSparesTheCopy(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
	w.conflict()
	w.by = "writer"
	h := w.open("doc", true)
	must(t, h.Truncate(t.Context(), 0))
	w.put(h, 0, "ha")
	w.crash()
	w.settle()
	w.device(map[string]string{"doc": "theirs", "doc (conflict": "ours 1", "doc (recovered": "ha"})
	if n := w.told(); len(n) != 2 || n[1].Kind != NoticeRecovered {
		t.Fatalf("%+v", n)
	}
}

// The notes can't be written, so the file still counts as open while it is saved. The save arrives without an answer.
func TestChangeAfterASaveWithoutNotes(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, func(o *Options) { o.SaveAfter = 100 * time.Millisecond; o.IdleAfter = time.Hour })
	h := w.open("doc", true)
	w.put(h, 0, "first")
	n := w.notes()
	must(t, os.Mkdir(n+".next", 0o700))
	again := w.noNotes(n)
	hit := w.s.Once(fakeserver.Done, "put", fakeserver.ErrSilent)
	h.Close()
	<-hit
	h, err := w.c.Open("doc", nil, true, "")
	must(t, err)
	w.put(h, 0, "SECOND, longer")
	again()
	must(t, os.Remove(n+".next"))
	must(t, h.Sync())
	h.Close()
	w.settle()
	w.device(map[string]string{"doc": "SECOND, longer"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

// A file is copied here twice with its time, and the first copy gets another name before its save is confirmed.
func TestCleanUpSparesTheNextCopy(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	w.s.Server.Storage.Precision = time.Second
	paste := func() {
		h, err := w.c.Open("photo.jpg", nil, true, "")
		must(t, err)
		w.put(h, 0, "pixels")
		h.SetTime(1700000000e9)
		h.Close()
	}
	hit := w.s.Once(fakeserver.Received, "put", fakeserver.ErrCut)
	paste()
	<-hit
	release := w.c.Hold("photo.jpg")
	w.c.Rename("photo.jpg", "photo-1.jpg", Renamed{})
	paste()
	w.until("saved", func() bool { return w.on("pixels") })
	release()
	w.settle()
	w.device(map[string]string{"photo.jpg": "pixels", "photo-1.jpg": "pixels"})
}

func TestHandleOfADeletedFile(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("doc", "AAAAAAAAAA")
	w.by = "a"
	h := w.open("doc", true)
	w.readAll(h)
	w.s.Storage.Delete("doc")
	w.by = "b"
	w.write("doc", "bbbbbbbbbb")
	if _, err := h.WriteAt(t.Context(), []byte("AAA"), 3); !errors.Is(err, ErrOld) {
		t.Error(err)
	}
	h.Close()
	w.settle()
	w.device(map[string]string{"doc": "bbbbbbbbbb"})
}

// The copy is opened, or changed, only when the save to it is on its way already.
func TestCopyOpenedDuringTheSave(t *testing.T) {
	fakeOnly(t)
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint("changed ", changed), func(t *testing.T) {
			w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
			copied := w.conflict()
			arrived, on := make(chan struct{}), make(chan struct{})
			var once sync.Once
			w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
				if p == fakeserver.Received && r.Op == "put" && r.Path == copied {
					once.Do(func() { close(arrived); <-on })
				}
				return nil
			})
			w.by = "writer"
			h := w.open("doc", true)
			must(t, h.Truncate(t.Context(), 0))
			w.put(h, 0, "ours 2")
			h.it.mu.Lock()
			h.it.queue(0)
			h.it.mu.Unlock()
			<-arrived
			w.by = "editor"
			e := w.open(copied, true)
			if changed {
				w.put(e, 0, "EDITED")
			} else {
				w.readAll(e)
			}
			close(on)
			w.until("saved", func() bool { return !h.it.changed() })
			_, err := e.WriteAt(t.Context(), []byte("EDITED BY HAND"), 0)
			if changed && err != nil || !changed && !errors.Is(err, ErrOld) {
				t.Error(err)
			}
			w.put(h, 0, "ours 3, long work")
			must(t, h.Sync())
			h.Close()
			e.Close()
			w.settle()
			if !w.on("ours 3, long work") || w.on("EDITED BY HAND") != changed || !w.on("theirs") {
				t.Fatal(w.s.Storage.Names())
			}
			w.c.mu.Lock()
			defer w.c.mu.Unlock()
			for id, it := range w.c.items {
				if id == it.id {
					t.Error("an item is left that no path leads to")
				}
			}
		})
	}
}

// A program moves the old file away, writes the new one and deletes the old one. After a crash only a part of the new
// one may be here, so the old one stays.
func TestHalfFileSparesTheBackup(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
	w.s.Storage.Write("doc~", "the whole old file")
	v := w.stat("doc~")
	h := w.open("doc", true)
	w.put(h, 0, "half")
	if !w.c.Withhold("doc~", &Version{v.Size, v.MTime}, "doc") {
		t.Fatal("not withheld")
	}
	w.crash()
	w.settle()
	w.device(map[string]string{"doc": "half", "doc~": "the whole old file"})
	if w.c.Withheld("doc~", 0) {
		t.Error("it is hidden")
	}
}

// On Linux, only the first sync after a failure of the disk tells of it.
func TestDiskRefusesContents(t *testing.T) {
	var refuse atomic.Bool
	was := syncFile
	syncFile = func(f *os.File, flush func(*os.File) error) error {
		if refuse.CompareAndSwap(true, false) {
			return errors.New("refused")
		}
		return flush(f)
	}
	t.Cleanup(func() { syncFile = was }) // after the cache is closed
	for _, how := range []string{"save", "fsync"} {
		t.Run(how, func(t *testing.T) {
			w := newWorld(t, nil)
			w.s.Down(true)
			h, err := w.c.Open("doc", nil, true, "")
			must(t, err)
			w.put(h, 0, "contents")
			refuse.Store(true)
			if how == "fsync" {
				for range 2 {
					if h.Sync() == nil {
						t.Error("fsync says that all is well")
					}
				}
			}
			h.Close()
			w.until("tried", func() bool { return !refuse.Load() })
			time.Sleep(50 * time.Millisecond)
			i, err := readInfo(w.notes())
			must(t, err)
			if !i.Open {
				t.Error("the notes say that the file is whole")
			}
			w.s.Down(false)
			w.settle()
			w.device(map[string]string{"doc": "contents"})
			if got := w.read("doc"); got != "contents" {
				t.Errorf("%q", got)
			}
			w.write("doc", "once more") // this is another file for the disk
			must(t, w.c.Sync("doc"))
			w.settle()
			w.device(map[string]string{"doc": "once more"})
		})
	}
}

// Many files weren't saved when the computer stopped. The first saves must not end while the others are still found.
func TestStartWithManyUnsavedFiles(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.SaveAfter = time.Hour })
	want := map[string]string{}
	for i := range 300 {
		name := fmt.Sprint("f", i)
		h, err := w.c.Open(name, nil, true, "")
		must(t, err)
		w.put(h, 0, name)
		h.Close()
		want[name] = name
	}
	w.until("safe", func() bool {
		w.c.mu.Lock()
		defer w.c.mu.Unlock()
		return !slices.ContainsFunc(w.c.all(), func(it *Item) bool {
			it.mu.Lock()
			defer it.mu.Unlock()
			return it.info.Open
		})
	})
	w.crash()
	w.settle()
	w.device(want)
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

// A start finds an unsaved file, and beside it the notes of one without changes that had the same name.
func TestUnsavedFileBesideACleanOne(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
	copied := w.conflict()
	arrived, on := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Received && r.Op == "put" && r.Path == copied {
			once.Do(func() { close(arrived); <-on })
		}
		return nil
	})
	w.by = "writer"
	h := w.open("doc", true)
	must(t, h.Truncate(t.Context(), 0))
	w.put(h, 0, "ours 2")
	h.it.mu.Lock()
	h.it.queue(0)
	h.it.mu.Unlock()
	<-arrived
	w.by = "editor"
	e := w.open(copied, true)
	w.put(e, 0, "EDITED")
	close(on)
	w.until("saved", func() bool { return w.on("ours 2") && !h.it.changed() })
	w.s.Down(true)
	must(t, e.Sync())
	w.c.Close()
	w.notes()           // only of one file, as no path led to the other
	for i := range 20 { // the order of what is found is another one each time
		_, meta := w.c.files("0123456789abcdef")
		must(t, (&info{Name: copied, Seq: 1, Used: time.Now()}).write(meta, false))
		must(t, os.WriteFile(filepath.Join(w.c.dir, "0123456789abcdef"+dataSuffix), nil, 0o600))
		w.start()
		if n, _ := w.c.Unsaved(); n != 1 {
			t.Fatalf("start %d: %d unsaved files, though there is one: nobody saves it, nor says so (Left: %d)", i, n, Left(w.dir))
		}
		w.c.Close()
	}
}

// The names of temporary files aren't kept for ever.
func TestNotesOfTemporaryNamesGo(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.SaveAfter = time.Hour })
	w.write("tmp", "new")
	w.c.Rename("tmp", "doc", Renamed{})
	if w.c.seen[w.c.key("tmp")] == nil {
		t.Fatal("nothing was noted")
	}
	w.settle()
	w.c.Close()
	w.start()
	if s := w.c.seen[w.c.key("tmp")]; s != nil {
		t.Fatalf("%+v", s.Sights)
	}
}

// A file that we took away is put back, with its old time. Who hasn't read it can't replace it once it was seen there again.
func TestTakenAwayAndPutBack(t *testing.T) {
	w := newWorld(t, nil)
	v1, v2 := Version{1, 1}, Version{2, 2}
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	w.c.saw("doc", v1, "a")
	w.c.saw("doc", v2, "b")
	w.c.seenRemoved("doc", &v2)
	if w.c.basisOf("doc", v2, "a") != nil {
		t.Fatal("what we took away may be replaced")
	}
	w.c.saw("doc", v2, "b")
	if w.c.basisOf("doc", v2, "a") == nil {
		t.Fatal("a hasn't read it")
	}
}
