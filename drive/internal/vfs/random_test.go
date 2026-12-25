package vfs

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests below do things in a random order. PROCY_TEST_SEEDS is how many orders, and PROCY_TEST_SEED the only one, which
// is in the name of a test that failed. The order of what happens at the same time differs all the same.
func seeds(t *testing.T, n int, f func(t *testing.T, r *rand.Rand)) {
	if k, err := strconv.Atoi(os.Getenv("PROCY_TEST_SEEDS")); err == nil {
		n = k
	}
	from := 0
	if k, err := strconv.Atoi(os.Getenv("PROCY_TEST_SEED")); err == nil {
		from, n = k, 1
	}
	for seed := from; seed < from+n; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			f(t, rand.New(rand.NewPCG(uint64(seed), 7))) //nolint:gosec // G404, G115: a test
		})
	}
}

var wayNames = []string{"in place", "in place, cut at the end", "new file over the old", "new file over the old, saved before", "old one aside", "old one aside, saved before", "backup"}

func cuts(s *server, r *rand.Rand, one int) {
	var mu sync.Mutex
	calm := 0
	q := rand.New(rand.NewPCG(r.Uint64(), 1)) //nolint:gosec // G404: a test
	s.cutSome(func() bool {
		mu.Lock()
		defer mu.Unlock()
		if calm--; calm < 0 && q.IntN(one) == 0 {
			calm = 12
			return true
		}
		return false
	})
}

// One editor, nobody else changes anything: never a copy, a notice or an error.
func TestRandomOneEditor(t *testing.T) {
	seeds(t, 100, func(t *testing.T, r *rand.Rand) {
		s := newServer(t)
		precision, foldCase, inPlace := r.IntN(2) == 0, r.IntN(2) == 0, r.IntN(3) == 0
		if s.Server != nil { // a bucket keeps seconds, and has its own case
			if precision {
				s.Server.Storage.Precision = time.Second
			}
			s.Server.Storage.FoldCase, s.InPlace = foldCase, inPlace
		}
		if r.IntN(3) > 0 {
			s.Storage.Write("doc", "v0")
		}
		p := newComputer(t, s, "pc", func(o *Options) {
			o.Cache.SaveAfter = time.Duration(1+r.IntN(30)) * time.Millisecond
			o.Cache.IdleAfter = time.Duration(10+r.IntN(60)) * time.Millisecond
			o.Fresh = time.Duration(1+r.IntN(50)) * time.Millisecond
			if s.Server != nil {
				o.Cache.TimeStep = max(s.Server.Storage.Precision, 1)
			}
		})
		if r.IntN(2) == 0 {
			cuts(s, r, 25)
		}
		p.by = "ed"
		log := []string{}
		var hs []*Handle
		last := "v0"
		_, there := s.Storage.Read("doc")
		for i := range 12 {
			if there && r.IntN(3) > 0 {
				if got := p.read("doc"); got != last {
					t.Fatalf("%q not %q after %v", got, last, log)
				}
			}
			if there && r.IntN(4) == 0 {
				p.readAs("indexer", "doc")
				log = append(log, "indexer")
			}
			if there && r.IntN(4) == 0 {
				h, err := p.node("doc").Open(p.ctx(), Mode{Write: r.IntN(2) == 0})
				p.must(err)
				hs = append(hs, h)
				log = append(log, "keeps open")
			}
			w := wayNames[r.IntN(len(wayNames))]
			if !there {
				w = "in place"
			}
			last = fmt.Sprintf("version %d %s", i, strings.Repeat("x", r.IntN(4)))
			log = append(log, w)
			ways[w](p, "doc", last)
			there = true
			if r.IntN(3) == 0 { // in one handle, with pauses
				last += " more"
				h, err := p.node("doc").Open(p.ctx(), Mode{Write: true})
				p.must(err)
				time.Sleep(time.Duration(r.IntN(40)) * time.Millisecond)
				for k := range len(last) {
					if _, err := h.WriteAt(p.ctx(), []byte(last[k:k+1]), int64(k)); err != nil {
						t.Fatalf("%v after %v", err, log)
					}
					if r.IntN(20) == 0 {
						time.Sleep(time.Duration(r.IntN(40)) * time.Millisecond)
					}
				}
				if r.IntN(2) == 0 {
					p.must(h.Sync())
				}
				h.Close()
				log = append(log, "slowly")
			}
			if r.IntN(3) == 0 && len(hs) > 0 {
				hs[0].Close()
				hs = hs[1:]
			}
			if r.IntN(8) == 0 {
				p.remove("doc")
				there = false
				log = append(log, "deleted")
			}
			if r.IntN(2) == 0 {
				time.Sleep(time.Duration(r.IntN(50)) * time.Millisecond)
			}
		}
		for _, h := range hs {
			h.Close()
		}
		p.settle()
		want := map[string]string{}
		if there {
			want["doc"] = last
		}
		if got := device(s); fmt.Sprint(got) != fmt.Sprint(want) || len(s.Storage.Names()) != len(want) || len(p.told()) != 0 {
			t.Fatalf("%v not %v; told %v; %v", got, want, p.told(), log)
		}
	})
}

// a has read only v0 and saves in all ways. b reads, and changes what it has read, also in a handle that stays open. A
// colleague changes the file. What the colleague did last, what a saved last, and what b did last, isn't lost.
func TestRandomThree(t *testing.T) {
	seeds(t, 100, func(t *testing.T, r *rand.Rand) {
		s := newServer(t)
		s.Storage.Write("doc", "V0.")
		p := newComputer(t, s, "pc", func(o *Options) {
			o.Cache.SaveAfter = time.Duration(1+r.IntN(30)) * time.Millisecond
			o.Cache.IdleAfter = time.Duration(10+r.IntN(60)) * time.Millisecond
			o.Fresh = time.Duration(1+r.IntN(50)) * time.Millisecond
		})
		if r.IntN(2) == 0 {
			cuts(s, r, 25)
		}
		p.readAs("a", "doc")
		log := []string{}
		t.Cleanup(func() {
			if t.Failed() {
				t.Log(strings.Join(log, "; "))
			}
		})
		lastA, lastB, based, v := "", "", false, "V0."
		var h *Handle
		var off int64
		for i := range 14 {
			switch n := r.IntN(7); {
			case n == 0 && i < 8:
				v = fmt.Sprintf("V%d.", i+1)
				s.Storage.Write("doc", v)
				p.v.stale("doc")
				lastA, lastB, based = "", "", false // the colleague may have replaced them
				log = append(log, "colleague "+v)
			case n <= 2 && v != "V0.":
				w := wayNames[r.IntN(len(wayNames))]
				if _, changed := p.v.c.Changed("doc"); strings.HasPrefix(w, "in place") && changed && p.v.c.Writer("doc") == "b" {
					continue // EBUSY, and rightly so
				}
				p.by = "a"
				lastA, based = fmt.Sprintf("a%d.", i), false // b's handle may be one of a replaced file now
				log = append(log, lastA+" "+w)
				func() {
					defer func() { p.by = "" }()
					ways[w](p, "doc", lastA)
				}()
			case n == 3 && h == nil:
				x, err := p.node("doc").Open(As(t.Context(), "b"), Mode{Write: true})
				if err != nil {
					log = append(log, fmt.Sprint("b can't open: ", err))
					continue
				}
				h = x
				b := make([]byte, 100)
				k, _ := h.ReadAt(p.ctx(), b, 0)
				off = int64(k)
				based = strings.HasPrefix(string(b[:k]), v)
				log = append(log, fmt.Sprintf("b opens %q", b[:k]))
			case n <= 5 && h != nil:
				mark := fmt.Sprintf("b%d.", i)
				if !based {
					lastA = "" // it may be a's file that b changes
				}
				k, err := h.WriteAt(p.ctx(), []byte(mark), off)
				off += int64(k)
				if err == nil && h.Sync() == nil && based {
					lastB = mark
				}
				log = append(log, fmt.Sprint("b writes ", mark, err))
			case n == 6 && h != nil:
				h.Close()
				h = nil
				log = append(log, "b closes")
			}
			if r.IntN(2) == 0 {
				time.Sleep(time.Duration(r.IntN(60)) * time.Millisecond)
			}
		}
		if h != nil {
			h.Close()
		}
		p.settle()
		for _, x := range []string{v, lastA, lastB} {
			if !p.has(x) {
				t.Fatalf("%s isn't there: %v %v; %s", x, s.Storage.Names(), device(s), strings.Join(log, "; "))
			}
		}
	})
}

// One program saves files in all ways and renames their folder; the program crashes now and then, with and without a connection.
func TestRandomCrashes(t *testing.T) {
	seeds(t, 60, func(t *testing.T, r *rand.Rand) {
		s := newServer(t)
		if inPlace := r.IntN(3) == 0; s.Server != nil {
			s.InPlace = inPlace
		}
		root, dir, n := t.TempDir(), "d", 5
		last := map[string]string{}
		for i := range n {
			name := fmt.Sprintf("f%d", i)
			last[name] = "v0 " + name + "."
			s.Storage.Write(dir+"/"+name, last[name])
		}
		log := []string{}
		t.Cleanup(func() {
			if t.Failed() {
				t.Log(strings.Join(log, "; "))
			}
		})
		at := 0
		start := func() *computer {
			p := newComputer(t, s, "pc", func(o *Options) {
				o.Cache.Dir = path.Join(root, fmt.Sprint(at))
				o.Cache.SaveAfter = time.Duration(1+r.IntN(30)) * time.Millisecond
				o.Cache.IdleAfter = time.Duration(10+r.IntN(60)) * time.Millisecond
				o.Fresh = time.Duration(1+r.IntN(50)) * time.Millisecond
			})
			p.by = "ed"
			return p
		}
		p := start()
		for i := range 25 {
			name := fmt.Sprintf("f%d", r.IntN(n))
			switch k := r.IntN(12); {
			case k < 8:
				w := wayNames[r.IntN(len(wayNames))]
				last[name] = fmt.Sprintf("%d %s.", i, name)
				log = append(log, dir+"/"+name+" "+w)
				ways[w](p, dir+"/"+name, last[name])
			case k < 9:
				to := map[string]string{"d": "e", "e": "d"}[dir]
				log = append(log, "folder is "+to)
				p.rename(dir, to)
				dir = to
			case k < 11:
				s.Down(true)
				time.Sleep(time.Duration(r.IntN(15)) * time.Millisecond)
				next := path.Join(root, fmt.Sprint(at+1))
				for os.CopyFS(next, os.DirFS(path.Join(root, fmt.Sprint(at)))) != nil { // a file went away
					p.must(os.RemoveAll(next))
				}
				p.v.Close()
				s.Down(false)
				at++
				log = append(log, "crash")
				p = start()
			}
			if r.IntN(2) == 0 {
				time.Sleep(time.Duration(r.IntN(60)) * time.Millisecond)
			}
		}
		p.settle()
		for name, x := range last {
			if !p.has(x) {
				t.Errorf("%s of %s isn't there", x, name)
			}
		}
		if t.Failed() {
			all := ""
			for _, n := range s.Storage.Names() {
				d, _ := s.Storage.Read(n)
				all += fmt.Sprintf("%s=%q ", n, d)
			}
			t.Log(all, p.told())
		}
	})
}
