package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

func quick() *times { return Options{}.Quick().times }

func noHeader(context.Context) (http.Header, error) { return nil, nil }

func start(t *testing.T, s *fakeserver.Server, change func(*Options)) *Client {
	t.Helper()
	o := Options{URL: s.Socket(), Target: Target{Kind: KindSFTP, ClientID: "c1"}, Header: noHeader, times: quick()}
	if change != nil {
		change(&o)
	}
	c := New(o)
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan struct{})
	go func() { c.Run(ctx); close(over) }()
	t.Cleanup(func() { cancel(); <-over })
	return c
}

func reach(t *testing.T, c *Client, p Phase) State {
	t.Helper()
	limit := time.After(5 * time.Second)
	for {
		s, changed := c.State()
		if s.Phase == p {
			return s
		}
		select {
		case <-changed:
		case <-limit:
			t.Fatalf("the phase is %q (%v), not %q", s.Phase, s.Err, p)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, c *Client, path string, off, length int64, x *Expect) (string, *Entry) {
	t.Helper()
	var b bytes.Buffer
	e, err := c.Read(t.Context(), path, off, length, x, func(p []byte) error { b.Write(p); return nil })
	must(t, err)
	return b.String(), e
}

func big(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%08d", i)
	}
	return b.String()[:n]
}

func TestRequests(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("a.txt", "hello")
	s.Storage.Write("dir/b.txt", big(5<<20))
	c := start(t, s, nil)
	ctx := t.Context()

	all, err := c.List(ctx, "")
	must(t, err)
	if len(all) != 2 || all[0].Name != "a.txt" || all[0].Size != 5 || !all[1].Dir {
		t.Fatalf("%+v", all)
	}
	e, err := c.Stat(ctx, "a.txt")
	must(t, err)
	if got, again := readAll(t, c, "a.txt", 0, 0, e.Expected()); got != "hello" || *again != *e {
		t.Fatalf("%q %+v", got, again)
	}
	if got, _ := readAll(t, c, "dir/b.txt", 0, 0, nil); got != big(5<<20) {
		t.Fatal("a large file is different")
	}
	if got, _ := readAll(t, c, "dir/b.txt", 100, 10, nil); got != big(200)[100:110] {
		t.Fatalf("%q", got)
	}
	for _, size := range []int{0, 1, 300 << 10, 9 << 20} {
		name := fmt.Sprintf("dir/put%d", size)
		e, err := c.Put(ctx, name, int64(size), 1234567, &Expect{Absent: true}, strings.NewReader(big(size)))
		must(t, err)
		if got, _ := s.Storage.Read(name); got != big(size) || e.MTime != 1234567 || e.Size != int64(size) {
			t.Fatalf("%s: %d bytes, %+v", name, len(got), e)
		}
	}
	_, err = c.Put(ctx, "a.txt", 1, 1, &Expect{Absent: true}, strings.NewReader("x"))
	if Code(err) != CodeChanged {
		t.Fatal(err)
	}
	must(t, c.Mkdir(ctx, "new"))
	if err := c.Mkdir(ctx, "new"); Code(err) != CodeExists {
		t.Fatal(err)
	}
	for _, x := range []*Expect{{Absent: true}, {Size: 5 << 20, MTime: 1}} {
		if _, err := c.Rename(ctx, "a.txt", "dir/b.txt", true, x); Code(err) != CodeChanged {
			t.Fatal(err)
		}
	}
	e, err = c.Rename(ctx, "a.txt", "new/c.txt", true, &Expect{Absent: true})
	must(t, err)
	if e.Name != "c.txt" {
		t.Fatalf("%+v", e)
	}
	if err := c.Remove(ctx, "new", true); Code(err) != CodeNotEmpty {
		t.Fatal(err)
	}
	if err := c.RemoveIf(ctx, "new/c.txt", &Expect{Size: e.Size, MTime: e.MTime + 1}); Code(err) != CodeChanged {
		t.Fatal(err)
	}
	must(t, c.RemoveIf(ctx, "new/c.txt", e.Expected()))
	must(t, c.Remove(ctx, "new", true))
	e, err = c.SetTime(ctx, "dir/b.txt", 99, nil)
	must(t, err)
	if e.MTime != 99 {
		t.Fatalf("%+v", e)
	}
	total, free, err := c.Space(ctx)
	must(t, err)
	if total == 0 || free == 0 {
		t.Fatal(total, free)
	}
	if c.Stats().Read.Load() < 5<<20 || c.Stats().Written.Load() < 9<<20 {
		t.Fatal("not counted")
	}
}

func TestPathsThatLeadOut(t *testing.T) {
	s := fakeserver.New(t)
	c := start(t, s, nil)
	for _, p := range []string{"..", "a/../b", "/etc", "a//b", "a/", ".", "a\x00b", strings.Repeat("x/", 3000) + "x"} {
		if _, err := c.Stat(t.Context(), p); Code(err) != CodeBadName {
			t.Errorf("%.20q: %v", p, err)
		}
	}
	if r := s.Requests(); len(r) != 0 {
		t.Fatalf("sent %+v", r)
	}
}

// Safe requests are repeated after a break, others only if they weren't done.
func TestBreakDuringRequests(t *testing.T) {
	s := fakeserver.New(t)
	c := start(t, s, nil)
	ctx := t.Context()
	for _, at := range []fakeserver.Point{fakeserver.Asked, fakeserver.Done} {
		t.Run(string(at), func(t *testing.T) {
			s.Storage.Delete("d")
			s.Storage.Write("d/old", "old")
			run := func(op string, do func() error) {
				t.Helper()
				hit := s.Once(at, op, fakeserver.ErrCut)
				if err := do(); err != nil {
					t.Errorf("%s: %v", op, err)
				}
				select {
				case <-hit:
				default:
					t.Errorf("%s: no break", op)
				}
			}
			run("list", func() error { _, err := c.List(ctx, "d"); return err })
			run("stat", func() error { _, err := c.Stat(ctx, "d/old"); return err })
			run("space", func() error { _, _, err := c.Space(ctx); return err })
			run("set_time", func() error { _, err := c.SetTime(ctx, "d/old", 5, nil); return err })
			run("mkdir", func() error { return c.Mkdir(ctx, "d/sub") })
			run("rename", func() error { _, err := c.Rename(ctx, "d/old", "d/sub/new", false, nil); return err })
			run("remove", func() error { return c.Remove(ctx, "d/sub/new", false) })
			run("rmdir", func() error { return c.Remove(ctx, "d/sub", true) })
			if n := s.Storage.Names(); len(n) != 0 {
				t.Error(n)
			}
		})
	}
}

func TestReadGoesOnAfterABreak(t *testing.T) {
	s := fakeserver.New(t)
	e := s.Storage.Write("f", big(3<<20))
	c := start(t, s, nil)
	var cut atomic.Bool
	s.Hook(func(p fakeserver.Point, _ *fakeserver.Request, n int64) error {
		if p == fakeserver.Data && n >= 1<<20 && cut.CompareAndSwap(false, true) {
			time.Sleep(50 * time.Millisecond) // what was sent should arrive
			return fakeserver.ErrCut
		}
		return nil
	})
	x := &Expect{Size: e.Size, MTime: e.MTime}
	if got, _ := readAll(t, c, "f", 0, 0, x); got != big(3<<20) {
		t.Fatal("the parts don't fit")
	}
	var offsets []int64
	for _, r := range s.Requests() {
		offsets = append(offsets, r.Offset)
	}
	if len(offsets) != 2 || offsets[1] == 0 {
		t.Fatal(offsets)
	}

	// Without a version to expect the rest could be from another file.
	cut.Store(false)
	_, err := c.Read(t.Context(), "f", 0, 0, nil, func([]byte) error { return nil })
	if !errors.Is(err, ErrOffline) {
		t.Fatal(err)
	}

	// Another version, in the middle.
	cut.Store(false)
	_, err = c.Read(t.Context(), "f", 0, 0, x, func([]byte) error { s.Storage.Write("f", big(4<<20)); return nil })
	if Code(err) != CodeChanged {
		t.Fatal(err)
	}
}

func TestPutThatBreaks(t *testing.T) {
	for _, at := range []fakeserver.Point{fakeserver.Asked, fakeserver.Data, fakeserver.Received, fakeserver.Done} {
		t.Run(string(at), func(t *testing.T) {
			s := fakeserver.New(t)
			c := start(t, s, nil)
			s.Once(at, "put", fakeserver.ErrCut)
			_, err := c.Put(t.Context(), "f", 1<<20, 5, nil, strings.NewReader(big(1<<20)))
			if !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			reach(t, c, Connected)
			_, there := s.Storage.Read("f")
			if there != (at == fakeserver.Done) {
				t.Fatal(there)
			}
			n := 0
			for _, r := range s.Requests() {
				if r.Op == "put" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("%d puts", n)
			}
		})
	}
}

func TestPutThatIsCanceled(t *testing.T) {
	s := fakeserver.New(t)
	c := start(t, s, nil)
	ctx, cancel := context.WithCancel(t.Context())
	s.Hook(func(p fakeserver.Point, _ *fakeserver.Request, n int64) error {
		if p == fakeserver.Data && n > 1<<20 {
			cancel()
		}
		return nil
	})
	_, err := c.Put(ctx, "f", 8<<20, 5, nil, strings.NewReader(big(8<<20)))
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	// If it was saved anyway, that is what counts.
	ctx, cancel = context.WithCancel(t.Context())
	s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Done && r.Op == "put" {
			cancel()
			time.Sleep(50 * time.Millisecond)
		}
		return nil
	})
	if _, err := c.Put(ctx, "g", 5, 5, nil, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	// A file that can't be read isn't saved by half.
	s.Hook(nil)
	if _, err := c.Put(t.Context(), "h", 100, 5, nil, strings.NewReader("short")); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if _, there := s.Storage.Read("h"); there {
		t.Fatal("saved by half")
	}
	if s.Opened.Load() != 1 {
		t.Fatal("the connection broke")
	}
}

func TestAnswersThatNeverCome(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("f", "x")
	c := start(t, s, nil)
	s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p == fakeserver.Asked && r.Op == "stat" {
			return fakeserver.ErrSilent
		}
		return nil
	})
	ctx := t.Context()
	began := time.Now()
	if _, err := c.Stat(ctx, "f"); !errors.Is(err, ErrTimeout) {
		t.Fatal(err)
	}
	if d := time.Since(began); d > 4*time.Second {
		t.Fatal(d)
	}
	// The others go on, and the connection is replaced.
	if _, err := c.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for limit := time.Now().Add(5 * time.Second); s.Opened.Load() < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("the connection stayed")
		}
	}
}

// A line that is dead without saying so is noticed by the silence.
func TestDeadLine(t *testing.T) {
	s := fakeserver.New(t)
	c := start(t, s, nil)
	reach(t, c, Connected)
	block := make(chan struct{})
	defer close(block)
	s.Hook(func(_ fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if r.Op == "stat" {
			<-block
		}
		return nil
	})
	s.Delay = 10 * time.Second // also of pongs
	go func() { _, _ = c.Stat(t.Context(), "f") }()
	for limit := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if st, _ := c.State(); st.Phase != Connected {
			return
		}
		if time.Now().After(limit) {
			t.Fatal("not noticed")
		}
	}
}

func TestOffline(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("f", "x")
	c := start(t, s, nil)
	reach(t, c, Connected)
	s.Down(true)
	began := time.Now()
	_, err := c.Stat(t.Context(), "f")
	if d := time.Since(began); !errors.Is(err, ErrOffline) || d < 500*time.Millisecond || d > 2*time.Second {
		t.Fatal(err, d)
	}
	began = time.Now()
	if _, err := c.Stat(t.Context(), "f"); !errors.Is(err, ErrOffline) || time.Since(began) > 200*time.Millisecond {
		t.Fatal("later requests should fail at once", err)
	}
	s.Down(false)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	must(t, c.WaitConnected(ctx))
	_, err = c.Stat(t.Context(), "f")
	must(t, err)
}

func TestPausesGrow(t *testing.T) {
	c := New(Options{URL: "ws://localhost", Header: noHeader})
	for i, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second} {
		for range 50 {
			if d, stop := c.pause(i, errors.New("x")); stop || d < want/2 || d > want*3/2 {
				t.Fatal(i, d, stop)
			}
		}
	}
	if d, _ := c.pause(1000, errors.New("x")); d > 90*time.Second {
		t.Fatal(d)
	}
}

func TestExit(t *testing.T) {
	for reason, stops := range map[string]bool{
		"disconnected": true, "access_lost": true, "device_offline": false, "connection_lost": false, "server_stopping": false,
	} {
		t.Run(reason, func(t *testing.T) {
			s := fakeserver.New(t)
			c := start(t, s, nil)
			reach(t, c, Connected)
			s.Exit(reason)
			if stops {
				reach(t, c, Stopped)
				time.Sleep(200 * time.Millisecond)
				if n := s.Opened.Load(); n != 1 {
					t.Fatal("connected again by itself")
				}
				c.Retry(nil)
			}
			for limit := time.Now().Add(3 * time.Second); s.Opened.Load() < 2; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(limit) {
					t.Fatal("not connected again")
				}
			}
		})
	}
}

func TestManyAtOnce(t *testing.T) {
	s := fakeserver.New(t)
	s.Delay = time.Millisecond
	s.Limits.MaxRequests = 8
	s.Storage.Write("f", big(100<<10))
	c := start(t, s, nil)
	var all sync.WaitGroup
	for i := range 200 {
		all.Go(func() {
			var err error
			switch i % 3 {
			case 0:
				_, err = c.Stat(t.Context(), "f")
			case 1:
				_, err = c.Read(t.Context(), "f", 0, 0, nil, func([]byte) error { return nil })
			case 2:
				_, err = c.Put(t.Context(), fmt.Sprint("p", i), 1000, 1, nil, strings.NewReader(big(1000)))
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if s.Most.Load() > 8 || s.Opened.Load() != 1 {
		t.Fatal(s.Most.Load(), s.Opened.Load())
	}
}

// Readers that stop don't keep a folder from opening.
func TestStoppedReaders(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("f", big(20<<20))
	c := start(t, s, nil)
	ctx, cancel := context.WithCancel(t.Context())
	var all sync.WaitGroup
	var stuck atomic.Int32
	for range 40 {
		all.Go(func() {
			_, _ = c.Read(ctx, "f", 0, 0, nil, func([]byte) error { stuck.Add(1); <-ctx.Done(); return ctx.Err() })
		})
	}
	for stuck.Load() < 16 {
		time.Sleep(time.Millisecond)
	}
	_, err := c.List(t.Context(), "")
	must(t, err)
	_, err = c.Put(t.Context(), "g", 1, 1, nil, strings.NewReader("x"))
	must(t, err)
	cancel()
	all.Wait()
}

func TestHostileFrames(t *testing.T) {
	entry := func(name string) string { return fmt.Sprintf(`[{"name":%q,"size":1,"mtime":1}]`, name) }
	for name, c := range map[string]struct {
		frames func(id uint32) [][]byte
		ok     bool // the request gets its answer
	}{
		"unknown ids": {func(id uint32) [][]byte {
			return [][]byte{fakeserver.Frame(2, id+7, []byte("x")), fakeserver.Frame(1, id+9, []byte("{}")), fakeserver.Frame(1, id, []byte("{}"))}
		}, true},
		"names that lead out": {func(id uint32) [][]byte {
			return [][]byte{
				fakeserver.Frame(2, id, []byte(entry(".."))), fakeserver.Frame(2, id, []byte(entry("a/b"))),
				fakeserver.Frame(2, id, []byte(entry(""))), fakeserver.Frame(2, id, []byte(`[{"name":"n","size":-1}]`)), fakeserver.Frame(1, id, []byte("{}")),
			}
		}, true},
		"a short frame":      {func(uint32) [][]byte { return [][]byte{{1, 2}} }, false},
		"an unknown type":    {func(id uint32) [][]byte { return [][]byte{fakeserver.Frame(9, id, nil)} }, false},
		"no JSON":            {func(id uint32) [][]byte { return [][]byte{fakeserver.Frame(1, id, []byte("{"))} }, false},
		"bad entries":        {func(id uint32) [][]byte { return [][]byte{fakeserver.Frame(2, id, []byte("7"))} }, false},
		"credit of 3 bytes":  {func(id uint32) [][]byte { return [][]byte{fakeserver.Frame(4, id, []byte{1, 2, 3})} }, false},
		"a frame too large":  {func(id uint32) [][]byte { return [][]byte{fakeserver.Frame(2, id, make([]byte, 2<<20))} }, false},
		"more than max_data": {func(id uint32) [][]byte { return [][]byte{fakeserver.Frame(2, id, make([]byte, 300<<10))} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := fakeserver.New(t)
			var first atomic.Bool
			s.SignIn = func(conn *fakeserver.Conn, _ fakeserver.Open) error {
				if !first.CompareAndSwap(false, true) {
					return nil
				}
				must(t, conn.JSON(map[string]any{"type": "ready", "drive": map[string]any{
					"protocol": 1, "read_window": 1 << 20, "write_start": 1 << 18, "max_data": 1 << 18, "max_requests": 32,
				}}))
				for _, b := range c.frames(1) {
					time.Sleep(20 * time.Millisecond) // the request comes meanwhile
					if conn.Binary(b) != nil {
						break
					}
				}
				time.Sleep(200 * time.Millisecond)
				return errors.New("over")
			}
			client := start(t, s, nil)
			all, err := client.List(t.Context(), "")
			must(t, err) // at the latest on the next connection
			if len(all) != 0 {
				t.Fatalf("%+v", all)
			}
			if again := s.Opened.Load() > 0; again == c.ok {
				t.Fatal("connected again:", again)
			}
		})
	}
}

func TestReadThatGetsMoreThanItMay(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("f", big(1<<20))
	var first atomic.Bool
	s.SignIn = func(conn *fakeserver.Conn, _ fakeserver.Open) error {
		if !first.CompareAndSwap(false, true) {
			return nil
		}
		must(t, conn.JSON(map[string]any{"type": "ready", "drive": map[string]any{
			"protocol": 1, "read_window": 1 << 18, "write_start": 1 << 18, "max_data": 1 << 18, "max_requests": 32,
		}}))
		time.Sleep(50 * time.Millisecond)
		for range 1000 { // without credit for it
			if conn.Binary(fakeserver.Frame(2, 1, make([]byte, 1<<18))) != nil {
				return errors.New("good")
			}
		}
		t.Error("256 MB were taken")
		return errors.New("bad")
	}
	c := start(t, s, nil)
	_, err := c.Read(t.Context(), "f", 0, 0, &Expect{Size: 1, MTime: 1}, func([]byte) error { time.Sleep(time.Second); return nil })
	if err == nil {
		t.Fatal("no error")
	}
}

func TestAnotherProtocol(t *testing.T) {
	for _, drive := range []map[string]any{
		{"protocol": 2, "read_window": 1 << 20, "write_start": 1 << 18, "max_data": 1 << 18, "max_requests": 32},
		{"protocol": 1, "read_window": -1, "write_start": 1 << 18, "max_data": 1 << 18, "max_requests": 32},
		nil,
	} {
		s := fakeserver.New(t)
		s.SignIn = func(conn *fakeserver.Conn, _ fakeserver.Open) error {
			_ = conn.JSON(map[string]any{"type": "ready", "drive": drive})
			_ = conn.Receive(&struct{}{})
			return errors.New("over")
		}
		c := start(t, s, nil)
		for {
			if st, _ := c.State(); st.Err != nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
}

func TestUnsaved(t *testing.T) {
	s := fakeserver.New(t)
	c := start(t, s, nil)
	c.SetUnsaved(2, 100)
	for limit := time.Now().Add(3 * time.Second); !strings.Contains(s.State(), `"unsaved_files":2`); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal(s.State())
		}
	}
}

// The server ends a drive that sends many small frames, also if it gives the credit in small pieces itself.
func TestDataFramesAreLarge(t *testing.T) {
	s := fakeserver.New(t)
	s.Limits.CreditStep = 1000
	c := start(t, s, nil)
	reach(t, c, Connected)
	data := bytes.Repeat([]byte("x"), 8<<20+5)
	if _, err := c.Put(t.Context(), "f", int64(len(data)), 1, nil, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if n := s.Frames.Load(); n != 33 {
		t.Fatal(n)
	}
}

// A drive that has dropped keeps its place on the server for half a minute, so being refused for that passes.
func TestNoPlaceForADrive(t *testing.T) {
	for _, code := range []string{"too_many_sessions", "server_busy"} {
		if d, stop := (&Client{t: &defaultTimes}).pause(3, judge(code, "")); stop || d > 10*time.Second {
			t.Error(code, d, stop)
		}
		s := fakeserver.New(t)
		var tries atomic.Int64
		s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
			if n := tries.Add(1); n > 1 && n < 6 {
				_ = c.JSON(map[string]string{"type": "error", "code": code, "message": "full"})
				return errors.New("full")
			}
			return nil
		}
		c := start(t, s, nil)
		reach(t, c, Connected)
		s.Cut()
		for limit := time.Now().Add(10 * time.Second); s.Opened.Load() < 2; time.Sleep(time.Millisecond) {
			if time.Now().After(limit) {
				t.Fatal("not connected again")
			}
		}
	}
}

func TestSameTime(t *testing.T) {
	const at = 1797405547_987654321
	for got, want := range map[int64]bool{
		at: true, 1797405547_987654300: true, 1797405547_000000000: true,
		1797405548_000000000: false, 1797405547_987654200: false, 1797405540_000000000: false,
	} {
		if SameTime(at, got) != want {
			t.Error(got)
		}
	}
}

// The connection breaks, and the server does the rename only after we have looked whether it did.
func TestRenameIsDoneLate(t *testing.T) {
	s := fakeserver.New(t)
	s.Storage.Write("new", "ours")
	was := s.Storage.Write("f", "old")
	c := start(t, s, nil)
	asked := 0
	s.Hook(func(p fakeserver.Point, r *fakeserver.Request, _ int64) error {
		if p != fakeserver.Asked || r.Op != "rename" {
			return nil
		}
		if asked++; asked == 1 {
			return fakeserver.ErrCut
		}
		s.Storage.Delete("new")
		s.Storage.Write("f", "ours")
		return nil
	})
	e, err := c.Rename(t.Context(), "new", "f", true, &Expect{Size: was.Size, MTime: was.MTime})
	must(t, err)
	if e.Size != 4 || asked != 2 {
		t.Fatalf("%+v %d", e, asked)
	}
}
