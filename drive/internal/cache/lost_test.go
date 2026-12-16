package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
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
