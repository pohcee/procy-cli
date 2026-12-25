package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

type world struct {
	t   *testing.T
	s   *server
	r   testRemote
	c   *Cache
	dir string
	o   Options
	by  string // the program

	mu      sync.Mutex
	notices []Notice
	saved   []string
}

func newWorld(t *testing.T, change func(*Options)) *world {
	w := &world{t: t, s: newServer(t), dir: t.TempDir()}
	if w.s.bucket != nil {
		w.r = w.s.bucket.Remote(t)
	} else {
		w.r = connect(t, w.s.Server)
	}
	w.o = Options{
		Dir: w.dir, Computer: "office-pc", SaveAfter: 10 * time.Millisecond, IdleAfter: 200 * time.Millisecond,
		Patience: 50 * time.Millisecond, Retry: 50 * time.Millisecond,
		Notice: func(n Notice) { w.mu.Lock(); w.notices = append(w.notices, n); w.mu.Unlock() },
		Saved:  func(p string, _ *remote.Entry) { w.mu.Lock(); w.saved = append(w.saved, p); w.mu.Unlock() },
	}
	if change != nil {
		change(&w.o)
	}
	if w.s.bucket != nil {
		w.o.TimeStep = time.Second // what a bucket keeps
	}
	w.start()
	t.Cleanup(func() { w.c.Close() })
	return w
}

func connect(t *testing.T, s *fakeserver.Server) *remote.Client {
	r := remote.New(remote.Options{
		URL: s.Socket(), Target: remote.Target{Kind: remote.KindSFTP, ClientID: "c1"},
		Header: func(context.Context) (http.Header, error) { return nil, nil },
	}.Quick())
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { r.Run(ctx); close(over) }()
	t.Cleanup(func() { cancel(); <-over })
	return r
}

func (w *world) start() {
	w.t.Helper()
	c, err := New(w.r, w.o)
	must(w.t, err)
	w.c = c
}

// crash starts again with the files as they are now.
func (w *world) crash() {
	w.t.Helper()
	dir := w.t.TempDir()
	old := w.c
	// A crash leaves the files of one moment, so nothing may write to them while they are copied.
	old.seenMu.Lock()
	old.mu.Lock()
	items := old.all()
	for _, it := range items {
		it.mu.Lock()
	}
	err := os.CopyFS(dir, os.DirFS(w.dir))
	for _, it := range items {
		it.mu.Unlock()
	}
	old.mu.Unlock()
	old.seenMu.Unlock()
	must(w.t, err)
	old.stop()
	old.work.Wait()
	for _, it := range items {
		it.mu.Lock()
		it.closeData()
		it.mu.Unlock()
	}
	if old.seenLog != nil {
		_ = old.seenLog.Close()
	}
	w.dir, w.o.Dir = dir, dir
	w.start()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) stat(name string) *remote.Entry {
	w.t.Helper()
	e, err := w.r.Stat(w.t.Context(), name)
	if remote.Code(err) == remote.CodeNotFound {
		return nil
	}
	must(w.t, err)
	return e
}

func (w *world) open(name string, write bool) *Handle {
	w.t.Helper()
	asOf := w.c.Next() // a save may end between the answer and Open
	h, err := w.c.OpenAsOf(name, w.stat(name), asOf, write, w.by)
	must(w.t, err)
	return h
}

func (w *world) read(name string) string {
	w.t.Helper()
	h := w.open(name, false)
	defer h.Close()
	return w.readAll(h)
}

func (w *world) readAll(h *Handle) string {
	w.t.Helper()
	b, err := io.ReadAll(io.NewSectionReader(readerAt{w.t.Context(), h}, 0, 1<<40))
	must(w.t, err)
	return string(b)
}

type readerAt struct {
	ctx context.Context
	h   *Handle
}

func (r readerAt) ReadAt(b []byte, off int64) (int, error) { return r.h.ReadAt(r.ctx, b, off) }

func (w *world) put(h *Handle, off int64, data string) {
	w.t.Helper()
	_, err := h.WriteAt(w.t.Context(), []byte(data), off)
	must(w.t, err)
}

// write replaces a file as most programs do: cut it, write it, close it.
func (w *world) write(name, data string) {
	w.t.Helper()
	h := w.open(name, true)
	must(w.t, h.Truncate(w.t.Context(), 0))
	w.put(h, 0, data)
	h.Close()
}

func (w *world) settle() {
	w.t.Helper()
	for left, _ := w.c.Unsaved(); ; { // thousands of files may take long, but each of them is saved soon
		ctx, cancel := context.WithTimeout(w.t.Context(), 10*time.Second)
		err := w.c.Flush(ctx)
		cancel()
		if err == nil {
			return
		}
		before := left
		if left, _ = w.c.Unsaved(); left >= before {
			w.t.Fatalf("not saved: %+v", w.c.Pending())
		}
	}
}

func (w *world) told() []Notice {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Notice(nil), w.notices...)
}

// device checks what is on the device. The name of a copy is cut after its kind.
func (w *world) device(want map[string]string) {
	w.t.Helper()
	got := map[string]string{}
	for _, name := range w.s.Storage.Names() {
		data, _ := w.s.Storage.Read(name)
		if i := strings.Index(name, " ("); i >= 0 {
			name = name[:i+2+strings.IndexByte(name[i+2:], ',')]
		}
		got[name] = data
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		w.t.Fatalf("the device has\n%.1000v, not\n%.1000v", got, want)
	}
}

func big(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%08d", i)
	}
	return b.String()[:n]
}

func TestReadAndWrite(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("a.txt", "hello")
	large := big(20 << 20)
	w.s.Storage.Write("large", large)
	if got := w.read("a.txt"); got != "hello" {
		t.Fatalf("%q", got)
	}
	if w.read("large") != large {
		t.Fatal("a large file is different")
	}
	h := w.open("large", false)
	b := make([]byte, 100)
	_, err := h.ReadAt(t.Context(), b, 15<<20)
	must(t, err)
	if string(b) != large[15<<20:15<<20+100] {
		t.Fatal("a part is different")
	}
	if n, err := h.ReadAt(t.Context(), b, 20<<20-10); n != 10 || !errors.Is(err, io.EOF) {
		t.Fatal(n, err)
	}
	h.Close()

	w.write("a.txt", "changed")
	if got := w.read("a.txt"); got != "changed" {
		t.Fatalf("%q before it is saved", got)
	}
	w.write("new.txt", "new")
	w.write("empty.txt", "")
	h = w.open("a.txt", true)
	w.put(h, 7, "!")
	w.put(h, 0, "C")
	h.Close()
	w.settle()
	w.device(map[string]string{"a.txt": "Changed!", "new.txt": "new", "empty.txt": "", "large": large})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

func TestReadsOnlyWhatIsNeeded(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("large", big(64<<20))
	h := w.open("large", false)
	defer h.Close()
	b := make([]byte, 4096)
	for _, off := range []int64{60 << 20, 10 << 20, 30 << 20, 10<<20 + 4096} {
		_, err := h.ReadAt(t.Context(), b, off)
		must(t, err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := w.readBytes(); n > 8<<20 {
		t.Fatalf("%d bytes for four small reads", n)
	}
}

func TestChangeOfAPartKeepsTheRest(t *testing.T) {
	w := newWorld(t, nil)
	large := big(9 << 20)
	w.s.Storage.Write("f", large)
	h := w.open("f", true)
	w.put(h, 5<<20, "XYZ")
	must(t, h.Truncate(t.Context(), 8<<20))
	h.Close()
	w.settle()
	if got, _ := w.s.Storage.Read("f"); got != large[:5<<20]+"XYZ"+large[5<<20+3:8<<20] {
		t.Fatal("the rest of the file is different")
	}
}

func TestChangedOnBothSides(t *testing.T) {
	w := newWorld(t, nil)
	w.by = "editor"
	w.s.Storage.Write("report.docx", "one")
	if w.read("report.docx") != "one" {
		t.Fatal()
	}
	w.s.Storage.Write("report.docx", "theirs")
	w.write("report.docx", "ours") // the program had "one"
	w.settle()
	w.device(map[string]string{"report.docx": "theirs", "report (conflict": "ours"})
	n := w.told()
	if len(n) != 1 || n[0].Kind != NoticeConflict || n[0].Path != "report.docx" ||
		!strings.HasPrefix(n[0].Copy, "report (conflict, office-pc, 20") || !strings.HasSuffix(n[0].Copy, ").docx") {
		t.Fatalf("%+v", n)
	}
	// The program still has its own version, and goes on.
	w.write("report.docx", "ours 2")
	w.settle()
	w.device(map[string]string{"report.docx": "theirs", "report (conflict": "ours 2"})
	// Now it opens the other one.
	if got := w.read("report.docx"); got != "theirs" {
		t.Fatalf("%q", got)
	}
	w.write("report.docx", "merged")
	w.settle()
	w.device(map[string]string{"report.docx": "merged", "report (conflict": "ours 2"})
}

func TestChangedWhileOpen(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("f", "one")
	h := w.open("f", true)
	w.put(h, 3, " more")
	w.s.Storage.Write("f", "theirs")
	h.Close()
	w.settle()
	w.device(map[string]string{"f": "theirs", "f (conflict": "one more"})
}

func TestDeletedWhileOpen(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("dir/f", "one")
	h := w.open("dir/f", true)
	w.put(h, 3, " more")
	w.s.Storage.Delete("dir")
	h.Close()
	w.settle()
	w.device(map[string]string{"dir/f": "one more"})
}

func TestTwoNewFilesWithOneName(t *testing.T) {
	w := newWorld(t, nil)
	h := w.open("f", true)
	w.put(h, 0, "ours")
	w.s.Storage.Write("f", "theirs")
	h.Close()
	w.settle()
	w.device(map[string]string{"f": "theirs", "f (conflict": "ours"})
}

func TestSaveBreaksOff(t *testing.T) {
	fakeOnly(t)
	for _, step := range []time.Duration{time.Second, 100} { // as times come back over SFTP and SMB
		for _, p := range []fakeserver.Point{fakeserver.Asked, fakeserver.Data, fakeserver.Received, fakeserver.Done} {
			for _, broken := range []error{fakeserver.ErrCut, fakeserver.ErrSilent} {
				for _, size := range []int{10, 3 << 20, -10, -3 << 20} {
					t.Run(fmt.Sprint(step, p, broken, size), func(t *testing.T) {
						t.Parallel()
						w := newWorld(t, nil)
						w.s.InPlace = size < 0
						size := max(size, -size)
						w.s.Server.Storage.Precision = step
						w.s.Storage.Write("f", "old")
						w.read("f")
						w.s.Once(p, "put", broken)
						w.write("f", big(size))
						w.settle()
						w.write("f", big(size)+"!") // on what the device answered, not on what was sent
						w.settle()
						w.device(map[string]string{"f": big(size) + "!"})
						if n := w.told(); len(n) != 0 {
							t.Fatalf("%+v", n)
						}
					})
				}
			}
		}
	}
}

// A file that is rewritten in place has one byte more than was announced, a zero, until everything is there. If the
// connection breaks before, that tells whose it is. Its time tells nothing.
func TestDamagedByUs(t *testing.T) {
	fakeOnly(t)
	const ours = "half of it isn't enough"
	damaged := ours[:9] + strings.Repeat("\x00", len(ours)-9) + "\x00"
	now := func(*fakeserver.Request) int64 { return time.Now().UnixNano() }
	sent := func(r *fakeserver.Request) int64 { return r.MTime }
	both := func(theirs string) map[string]string { return map[string]string{"f": theirs, "f (conflict": ours} }
	saved := map[string]string{"f": ours}
	for _, c := range []struct {
		name, left string
		mtime      func(*fakeserver.Request) int64
		want       map[string]string
	}{
		{"damaged, with another time", damaged, now, saved},
		{"damaged, with a time long ago", damaged, func(*fakeserver.Request) int64 { return 1 }, saved},
		{"damaged, with the time that was sent", damaged, sent, saved},
		{"saved", ours, sent, saved},
		{"saved, with whole seconds", ours, func(r *fakeserver.Request) int64 { return r.MTime - r.MTime%1e9 }, saved},
		{"saved, with 100 ns", ours, func(r *fakeserver.Request) int64 { return r.MTime - r.MTime%100 }, saved},
		{"of somebody else, one byte more", ours + "!", sent, both(ours + "!")},
		{"of somebody else, two zeros more", ours + "\x00\x00", sent, both(ours + "\x00\x00")},
		{"of somebody else, another size with the time that was sent", "ha", sent, both("ha")},
		{"of somebody else, our size with another time", strings.ToUpper(ours), func(*fakeserver.Request) int64 { return 1 }, both(strings.ToUpper(ours))},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, nil)
			w.s.Storage.Write("f", "old")
			w.read("f")
			w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
				if p == fakeserver.Received && r.Op == "put" {
					w.s.Hook(nil)
					w.s.Storage.WriteAt("f", c.left, c.mtime(r))
					return fakeserver.ErrCut
				}
				return nil
			})
			w.write("f", ours)
			w.settle()
			w.device(c.want)
			if n := len(w.told()); n != len(c.want)-1 {
				t.Fatalf("%+v", w.told())
			}
		})
	}
}

// The server finishes a file that has arrived also without the computer, which meanwhile tries again.
func TestSaveIsFinishedLate(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	w.s.Storage.Write("f", "old")
	w.read("f")
	var mtime int64
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p != fakeserver.Received || r.Op != "put" {
			return nil
		}
		if mtime == 0 {
			mtime = r.MTime
			return fakeserver.ErrCut
		}
		w.s.Hook(nil)
		w.s.Storage.WriteAt("f", "ours", mtime)
		return nil
	})
	w.write("f", "ours")
	w.settle()
	w.device(map[string]string{"f": "ours"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

// Somebody else saves in the same second as we, where files have no finer times. The device's answer says that nothing of
// ours was written, so the file isn't ours.
func TestChangedInTheSameSecond(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	w.s.Server.Storage.Precision = time.Second
	w.s.Storage.Write("f", "old")
	w.read("f")
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Received && r.Op == "put" {
			w.s.Hook(nil)
			w.s.Storage.WriteAt("f", "theirs", r.MTime)
		}
		return nil
	})
	w.write("f", "ours")
	w.settle()
	w.device(map[string]string{"f": "theirs", "f (conflict": "ours"})
}

func TestChangedAfterASaveThatBrokeOff(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	w.s.Storage.Write("f", "old")
	w.read("f")
	first := true
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Received && r.Op == "put" && first {
			first = false
			go w.s.Storage.Write("f", "theirs")
			time.Sleep(20 * time.Millisecond)
			return fakeserver.ErrCut
		}
		return nil
	})
	w.write("f", "ours")
	w.settle()
	w.device(map[string]string{"f": "theirs", "f (conflict": "ours"})
}

func TestManyChangesWithBreaks(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	n := 0
	var mu sync.Mutex
	w.s.Hook(func(_ fakeserver.Point, r *fakeserver.Request, _ int64) error {
		mu.Lock()
		defer mu.Unlock()
		if n++; r.Op == "put" && n%7 == 0 {
			return fakeserver.ErrCut
		}
		return nil
	})
	last := ""
	for i := range 60 {
		last = fmt.Sprintf("version %03d", i) // all of one size
		w.write("f", last)
		time.Sleep(time.Duration(i%9) * 3 * time.Millisecond)
	}
	w.settle()
	w.device(map[string]string{"f": last})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

func TestCrash(t *testing.T) {
	fakeOnly(t)
	t.Run("before the save", func(t *testing.T) {
		w := newWorld(t, nil)
		w.s.Storage.Write("f", "old")
		w.s.Down(true)
		time.Sleep(50 * time.Millisecond)
		e := &remote.Entry{Name: "f", Size: 3, MTime: 0}
		w.s.Down(false)
		*e = *w.stat("f")
		w.s.Down(true)
		h, err := w.c.Open("f", e, true, "")
		must(t, err)
		must(t, h.Truncate(t.Context(), 0))
		w.put(h, 0, "ours")
		must(t, h.Sync()) // else it is recovered beside the old one
		h.Close()
		w.crash()
		if n, size := w.c.Unsaved(); n != 1 || size != 4 {
			t.Fatal(n, size)
		}
		w.s.Down(false)
		w.settle()
		w.device(map[string]string{"f": "ours"})
	})
	t.Run("and changed on the device", func(t *testing.T) {
		w := newWorld(t, nil)
		w.s.Storage.Write("f", "old")
		w.read("f")
		w.c.Hold("f")
		w.write("f", "ours")
		h := w.open("f", true)
		must(t, h.Sync())
		w.s.Storage.Write("f", "theirs")
		w.crash()
		w.settle()
		w.device(map[string]string{"f": "theirs", "f (conflict": "ours"})
	})
	t.Run("after the save without an answer", func(t *testing.T) {
		w := newWorld(t, nil)
		w.s.Storage.Write("f", "old")
		w.read("f")
		hit := w.s.Once(fakeserver.Done, "put", fakeserver.ErrSilent)
		w.write("f", "ours")
		<-hit
		w.crash()
		w.settle()
		w.device(map[string]string{"f": "ours"})
	})
	t.Run("while a program writes", func(t *testing.T) {
		w := newWorld(t, func(o *Options) { o.IdleAfter = time.Hour })
		w.s.Storage.Write("f", "old")
		h := w.open("f", true)
		must(t, h.Truncate(t.Context(), 0))
		w.put(h, 0, "ha")
		n := w.open("new", true)
		w.put(n, 0, "ha")
		w.crash()
		w.settle()
		w.device(map[string]string{"f": "old", "f (recovered": "ha", "new": "ha"})
		if n := w.told(); len(n) != 2 || n[0].Kind != NoticeRecovered || n[1].Kind != NoticeRecovered || (n[0].Copy == "") == (n[1].Copy == "") {
			t.Fatalf("%+v", n)
		}
	})
	t.Run("damaged notes", func(t *testing.T) {
		w := newWorld(t, nil)
		w.s.Down(true)
		h, err := w.c.Open("f", nil, true, "")
		must(t, err)
		w.put(h, 0, "ours")
		must(t, h.Sync()) // so that nothing writes the notes later
		h.Close()
		names, _ := filepath.Glob(filepath.Join(w.dir, "files", "*.json"))
		if len(names) != 1 {
			t.Fatal(names)
		}
		must(t, os.WriteFile(names[0], []byte("{"), 0o600))
		w.crash()
		n := w.told()
		if len(n) != 1 || n[0].Kind != NoticeLost {
			t.Fatalf("%+v", n)
		}
		b, err := os.ReadFile(n[0].Copy)
		must(t, err)
		if string(b) != "ours" {
			t.Fatalf("%q", b)
		}
	})
}

func TestCleanStartKeepsWhatWasRead(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("f", big(1<<20))
	w.read("f")
	w.c.Close()
	before := w.readBytes()
	w.start()
	if w.read("f") != big(1<<20) {
		t.Fatal()
	}
	if w.readBytes() != before {
		t.Fatal("it was read again")
	}
	w.s.Storage.Write("f", "other")
	if got := w.read("f"); got != "other" {
		t.Fatalf("%.20q", got)
	}
}

func TestRefusedSaveIsKeptAndTriedAgain(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	var mu sync.Mutex
	refuse := true
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		mu.Lock()
		defer mu.Unlock()
		if refuse && p == fakeserver.Asked && r.Op == "put" {
			return &fakeserver.Failure{Code: "no_space", Message: "The disk of the device is full."}
		}
		return nil
	})
	w.write("f", "ours")
	for begin := time.Now(); len(w.told()) == 0 && time.Since(begin) < 10*time.Second; {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // it is tried again meanwhile, and not told again
	n := w.told()
	if len(n) != 1 || n[0].Kind != NoticeFailed || !strings.Contains(n[0].Err, "full") {
		t.Fatalf("%+v", n)
	}
	if p := w.c.Pending(); len(p) != 1 || p[0].Path != "f" || p[0].Err == "" {
		t.Fatalf("%+v", p)
	}
	if got := w.read("f"); got != "ours" {
		t.Fatalf("%q", got)
	}
	mu.Lock()
	refuse = false
	mu.Unlock()
	w.settle()
	w.device(map[string]string{"f": "ours"})
}

// Flush doesn't wait for files that the device refuses for good (the person may not change them): it says so, and they
// stay. A refusal that may pass, such as a full disk, is waited for.
func TestFlushEndsWithRefusedSaves(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	var mu sync.Mutex
	code := "read_only"
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		mu.Lock()
		defer mu.Unlock()
		if code != "" && p == fakeserver.Asked && r.Op == "put" {
			return &fakeserver.Failure{Code: code, Message: "No."}
		}
		return nil
	})
	w.write("f", "ours")
	ctx, cancel := context.WithTimeout(w.t.Context(), 5*time.Second)
	defer cancel()
	if err := w.c.Flush(ctx); !errors.Is(err, ErrRefused) {
		t.Fatalf("%v", err)
	}
	if p := w.c.Pending(); len(p) != 1 || p[0].Path != "f" {
		t.Fatalf("%+v", p)
	}

	mu.Lock()
	code = "no_space"
	mu.Unlock()
	short, stop := context.WithTimeout(w.t.Context(), 300*time.Millisecond)
	defer stop()
	if err := w.c.Flush(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a full disk may get room: %v", err)
	}

	mu.Lock()
	code = ""
	mu.Unlock()
	w.settle()
	w.device(map[string]string{"f": "ours"})
}

func TestRename(t *testing.T) {
	t.Run("before it is on the device", func(t *testing.T) { // as Office and vim save
		w := newWorld(t, nil)
		w.s.Storage.Write("doc", "old")
		w.read("doc")
		release := w.c.Hold("tmp", "doc")
		w.write("tmp", "new")
		it := w.c.items["tmp"]
		it.mu.Lock()
		it.held++
		it._stop()
		it.mu.Unlock()
		w.c.Rename("tmp", "doc", Renamed{Replaced: w.stat("doc")})
		it.mu.Lock()
		it.held--
		it.queue(0)
		it.mu.Unlock()
		release()
		w.settle()
		w.device(map[string]string{"doc": "new"})
		if got := w.read("doc"); got != "new" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("of a file with changes", func(t *testing.T) {
		w := newWorld(t, func(o *Options) { o.SaveAfter = time.Hour })
		w.s.Storage.Write("a/f", "old")
		h := w.open("a/f", true)
		w.put(h, 3, "er")
		h.Close()
		release := w.c.Hold("a")
		_, err := w.r.Rename(t.Context(), "a", "b", false, nil)
		must(t, err)
		w.c.RenameDir("a", "b")
		release()
		w.settle()
		w.device(map[string]string{"b/f": "older"})
	})
}

func TestRemovedWhileOpen(t *testing.T) {
	w := newWorld(t, nil)
	h := w.open("f", true)
	w.put(h, 0, "temporary")
	w.c.Remove("f", nil)
	w.put(h, 9, "!")
	if got := w.readAll(h); got != "temporary!" {
		t.Fatalf("%q", got)
	}
	w.write("f", "another")
	h.Close()
	w.settle()
	w.device(map[string]string{"f": "another"})
	w.c.mu.Lock() // the notes are written under it
	files, _ := os.ReadDir(filepath.Join(w.dir, "files"))
	w.c.mu.Unlock()
	if len(files) != 3 { // the contents, the notes and a mark
		t.Fatal(files)
	}
}

func TestChangesWhileRead(t *testing.T) {
	w := newWorld(t, nil)
	w.s.Storage.Write("f", big(30<<20))
	h := w.open("f", false)
	defer h.Close()
	b := make([]byte, 100)
	_, err := h.ReadAt(t.Context(), b, 0)
	must(t, err)
	other := strings.Repeat("x", 25<<20)
	w.s.Storage.Write("f", other)
	_, err = h.ReadAt(t.Context(), b, 24<<20)
	must(t, err)
	if !bytes.Equal(b, []byte(other[:100])) {
		t.Fatalf("%q", b)
	}
	w.s.Storage.Delete("f")
	if _, err := h.ReadAt(t.Context(), b, 1<<20); !errors.Is(err, ErrGone) {
		t.Fatal(err)
	}
}

func TestSpaceOnThisComputer(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.MaxSize = 1 << 20 })
	for i := range 5 {
		name := fmt.Sprint("f", i)
		w.s.Storage.Write(name, big(500<<10))
		w.read(name)
	}
	w.s.Down(true)
	h, err := w.c.Open("unsaved", nil, true, "")
	must(t, err)
	w.put(h, 0, big(2<<20))
	h.Close()
	w.c.tidy(false)
	sum := int64(0)
	files, _ := filepath.Glob(filepath.Join(w.dir, "files", "*.data"))
	for _, f := range files {
		st, err := os.Stat(f)
		must(t, err)
		sum += st.Size()
	}
	if sum != 2<<20 {
		t.Fatalf("%d bytes in %d files, not only what isn't saved", sum, len(files))
	}
	w.s.Down(false)
	w.settle()
}

func TestOpenFileIsSavedWhenIdle(t *testing.T) {
	w := newWorld(t, nil)
	h := w.open("f", true)
	defer h.Close()
	w.put(h, 0, "one")
	for limit := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got, _ := w.s.Storage.Read("f"); got == "one" {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("not saved")
		}
	}
	w.put(h, 3, " two")
	h.Close()
	w.settle()
	w.device(map[string]string{"f": "one two"})
}

func TestSetTime(t *testing.T) {
	w := newWorld(t, nil)
	h := w.open("f", true)
	w.put(h, 0, "one")
	if !w.c.SetTime("f", 1e18) {
		t.Fatal()
	}
	h.Close()
	w.settle()
	if e := w.stat("f"); e.MTime != 1e18 {
		t.Fatalf("%+v", e)
	}
	if w.c.SetTime("f", 2e18) {
		t.Fatal("it isn't changed any more")
	}
}

func TestThousandsOfFiles(t *testing.T) {
	w := newWorld(t, nil)
	want := map[string]string{}
	for i := range 2000 {
		want[fmt.Sprintf("f%d", i)] = fmt.Sprint(i)
	}
	for k, v := range want {
		h, err := w.c.Open(k, nil, true, "")
		must(t, err)
		w.put(h, 0, v)
		h.Close()
	}
	w.settle()
	w.device(want)
}

// A save that got no answer is replaced by a new file of the same size. What the device has then isn't the new one.
func TestReplacedAfterASaveWithoutAnswer(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	w.s.Storage.Write("doc", "old")
	w.read("doc")
	hit := w.s.Once(fakeserver.Done, "put", fakeserver.ErrSilent)
	w.write("doc", "version 1")
	<-hit
	release := w.c.Hold("doc")
	w.write("tmp", "version 2")
	again := w.c.Hold("tmp")
	w.c.Rename("tmp", "doc", Renamed{Replaced: w.stat("doc")})
	again()
	release()
	w.settle()
	w.device(map[string]string{"doc": "version 2"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

// What an earlier save left under an old name is cleaned up while another file is saved with that name.
func TestCleanUpSparesANewSave(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	hit := w.s.Once(fakeserver.Done, "put", fakeserver.ErrSilent)
	w.write("a", "left")
	<-hit
	left := w.stat("a")
	release := w.c.Hold("a")
	w.c.Rename("a", "b", Renamed{})
	// A program reads what is there, and replaces it, just when the clean-up has looked at it.
	h, err := w.c.Open("a", left, true, "")
	must(t, err)
	if _, err := h.ReadAt(t.Context(), make([]byte, 4), 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	looked := make(chan struct{})
	var once sync.Once
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Done && r.Op == "stat" && r.Path == "a" {
			once.Do(func() { close(looked); time.Sleep(100 * time.Millisecond) })
		}
		return nil
	})
	release()
	<-looked
	must(t, h.Truncate(t.Context(), 0))
	w.put(h, 0, "new work")
	h.Close()
	w.settle()
	w.device(map[string]string{"a": "new work", "b": "left"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

// Somebody else replaces what an earlier save left under an old name, after the clean-up has looked at it.
func TestCleanUpSparesWhatOthersSave(t *testing.T) {
	fakeOnly(t)
	w := newWorld(t, nil)
	hit := w.s.Once(fakeserver.Done, "put", fakeserver.ErrSilent)
	w.write("a", "left")
	<-hit
	release := w.c.Hold("a")
	w.c.Rename("a", "b", Renamed{})
	w.s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Asked && r.Op == "remove" {
			w.s.Storage.Write("a", "theirs")
		}
		return nil
	})
	release()
	w.settle()
	w.device(map[string]string{"a": "theirs", "b": "left"})
	if n := w.told(); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}
