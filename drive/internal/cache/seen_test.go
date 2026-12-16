package cache

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/program"
)

// as runs do as another program.
func (w *world) as(name string, do func()) {
	was := w.by
	w.by = name
	do()
	w.by = was
}

// change is somebody else's, on another computer.
func (w *world) change(data string) { w.s.Storage.Write("doc", data) }

// A program that has read what is there may replace it, whatever others have seen before.
func TestNoCopyForWhoKnows(t *testing.T) {
	w := newWorld(t, nil)
	w.change("v1")
	for day := range 5 {
		w.as(fmt.Sprint("editor", day), func() { // started each day
			w.read("doc")
			for i := range 3 {
				w.write("doc", fmt.Sprint("ours", day, i))
				w.settle()
			}
		})
		w.as("indexer", func() { w.read("doc") })
		w.change(fmt.Sprint("theirs", day))
	}
	w.as("word", func() { // and one that always runs
		for i := range 3 {
			w.read("doc")
			w.write("doc", fmt.Sprint("word", i))
			w.settle()
			w.change(fmt.Sprint("theirs again", i))
		}
		w.read("doc")
		w.write("doc", "the last")
	})
	w.settle()
	w.device(map[string]string{"doc": "the last"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

// Our own programs on one file work as on a disk: the last one counts.
func TestNoCopyAmongOurPrograms(t *testing.T) {
	w := newWorld(t, nil)
	w.change("v1")
	w.as("editor", func() { w.read("doc") })
	w.as("formatter", func() { w.read("doc"); w.write("doc", "formatted"); w.settle() })
	w.as("editor", func() { w.write("doc", "edited"); w.settle() })
	w.as("script", func() { w.write("doc", "never read") })
	w.as("formatter", func() { w.read("doc"); w.write("doc", "formatted again") })
	w.settle()
	w.device(map[string]string{"doc": "formatted again"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

func TestCopyForWhoDoesntKnow(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(w *world)
	}{
		{"another program read it since", func(w *world) {
			w.as("editor", func() { w.read("doc") })
			w.change("theirs")
			w.as("indexer", func() { w.read("doc") })
			w.as("editor", func() { w.write("doc", "ours") })
		}},
		{"the writer has read nothing", func(w *world) { // it may bring what the editor has saved elsewhere
			w.as("editor", func() { w.read("doc") })
			w.change("theirs")
			w.as("cp", func() { w.write("doc", "ours") })
		}},
		{"after a save of ours", func(w *world) {
			w.as("editor", func() { w.read("doc"); w.write("doc", "ours 1"); w.settle() })
			w.change("theirs")
			w.as("indexer", func() { w.read("doc") })
			w.as("editor", func() { w.write("doc", "ours") })
		}},
		{"it has the old version open too", func(w *world) {
			w.by = "word"
			h := w.open("doc", false)
			w.readAll(h)
			w.change("theirs")
			w.read("doc") // for a backup, or to show what is different
			w.write("doc", "ours")
			h.Close()
		}},
		{"it was empty", func(w *world) {
			w.by = "editor"
			w.change("")
			w.open("doc", false).Close()
			w.change("theirs")
			w.write("doc", "ours")
		}},
		{"after a restart", func(w *world) {
			w.by = program.ID(os.Getpid())
			w.read("doc")
			w.c.Close()
			w.start()
			w.change("theirs")
			w.as("indexer", func() { w.read("doc") })
			w.write("doc", "ours")
		}},
		{"after a crash", func(w *world) {
			w.by = "editor" // that has ended by now
			w.read("doc")
			must(w.t, w.c.writeSeen(true))
			w.crash()
			w.change("theirs")
			w.as("cp", func() { w.write("doc", "ours") })
		}},
		{"somebody else made it at the same time", func(w *world) {
			w.s.Storage.Delete("doc")
			h := w.open("doc", true)
			w.change("theirs")
			w.put(h, 0, "ours")
			h.Close()
		}},
		{"it was read with changes that weren't saved yet", func(w *world) {
			w.as("editor", func() { w.read("doc"); w.write("doc", "ours 1") })
			w.as("formatter", func() { w.read("doc") })
			w.settle()
			w.change("theirs")
			w.as("indexer", func() { w.read("doc") })
			w.as("formatter", func() { w.write("doc", "ours") })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, nil)
			w.change("v1")
			c.do(w)
			w.settle()
			w.device(map[string]string{"doc": "theirs", "doc (conflict": "ours"})
			if n := w.told(); len(n) != 1 || n[0].Kind != NoticeConflict {
				t.Fatalf("%+v", n)
			}
		})
	}
}

// Saves go to the copy until the person has dealt with it.
func TestUntilTheCopyIsGone(t *testing.T) {
	w := newWorld(t, nil)
	w.change("v1")
	w.as("cat", func() { w.read("doc") })
	w.change("theirs")
	for i := range 3 {
		w.as(fmt.Sprint("cp", i), func() { w.write("doc", fmt.Sprint("ours ", i)) })
		w.settle()
		w.device(map[string]string{"doc": "theirs", "doc (conflict": fmt.Sprint("ours ", i)})
	}
	copied := w.told()[0].Copy
	now := w.stat(copied)
	e, err := w.r.Rename(t.Context(), copied, "mine", false, nil)
	must(t, err)
	w.c.Rename(copied, "mine", Renamed{Now: e})
	_ = now
	w.as("cp", func() { w.write("doc", "final") })
	w.settle()
	w.device(map[string]string{"doc": "final", "mine": "ours 2"})
	if n := w.told(); len(n) != 1 {
		t.Fatalf("%+v", n)
	}
}

// A program must not replace changes of another one which know more than it does.
func TestUnsavedChangesOfWhoKnows(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.SaveAfter = time.Hour })
	w.change("v1")
	w.as("old", func() { w.read("doc") })
	w.change("theirs")
	w.as("new", func() { w.read("doc"); w.write("doc", "theirs and ours") })
	w.as("old", func() {
		h := w.open("doc", true)
		defer h.Close()
		if err := h.Truncate(t.Context(), 0); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatal(err)
		}
		// Over it, with a new file: both are saved.
		w.write("tmp", "v1 and old")
		w.c.Rename("tmp", "doc", Renamed{Replaced: w.stat("doc"), By: []string{"old"}})
	})
	w.settle()
	w.device(map[string]string{"doc": "theirs and ours", "doc (conflict": "v1 and old"})
}

func TestWhatWasSeenIsWrittenOnce(t *testing.T) {
	w := newWorld(t, nil)
	w.change("v1")
	for i := range 5000 {
		w.c.mu.Lock()
		w.c.saw("doc", Version{int64(i), 1}, "editor")
		w.c.mu.Unlock()
		if i%10 == 0 {
			must(t, w.c.writeSeen(false))
		}
	}
	w.c.Close()
	st, err := os.Stat(w.c.seenFile())
	must(t, err)
	if st.Size() > 200000 {
		t.Fatal(st.Size())
	}
	w.start()
	if s := w.c.seen["doc"]; s == nil || len(s.Sights) != 1 || s.Sights[0].Size != 4999 {
		t.Fatalf("%+v", s)
	}
}

func TestReserve(t *testing.T) {
	was := diskFree
	t.Cleanup(func() { diskFree = was })
	w := newWorld(t, func(o *Options) { o.Reserve = 100 << 20 })
	h := w.open("doc", true)
	defer h.Close()
	w.put(h, 0, "fits")
	diskFree = func(string) int64 { return 100 << 20 }
	if _, err := h.WriteAt(t.Context(), []byte("doesn't"), 4); !diskFull(err) {
		t.Fatal(err)
	}
	must(t, h.Sync())
	w.settle()
	w.device(map[string]string{"doc": "fits"})
}
