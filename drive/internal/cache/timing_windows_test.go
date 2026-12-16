package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var ntFlush = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtFlushBuffersFileEx")

func flushNoSync(f *os.File) error {
	var io [2]uintptr
	r, _, _ := ntFlush.Call(f.Fd(), 2, 0, 0, uintptr(unsafe.Pointer(&io)))
	if r != 0 {
		return windows.NTStatus(r)
	}
	return nil
}

// For now: which way to make small saves safe leaves programs the most.
func TestTiming(t *testing.T) {
	const n = 300
	note := &info{Name: "x", Size: 1}
	type one struct {
		p string
		f *os.File
	}
	whole := func(o one) {
		_ = o.f.Sync()
		_ = note.write(o.p+".json", true)
		_ = o.f.Close()
	}
	after := func(o one) { // what a save does besides
		_ = note.write(o.p+".json", false)
		_ = os.WriteFile(o.p+".clean", nil, 0o600)
		_ = note.write(o.p+".json", false)
	}
	group := func(all []one, how string) {
		for _, o := range all {
			if err := flushNoSync(o.f); err != nil {
				t.Error(err)
			}
			tmp, _ := os.Create(o.p + ".json.new2")
			_, _ = tmp.WriteString(`{"name": "some name"}`)
			if err := flushNoSync(tmp); err != nil {
				t.Error(err)
			}
			_ = tmp.Close()
		}
		if how == "two" {
			_ = all[0].f.Sync()
		}
		for _, o := range all {
			_ = replaceFile(o.p+".json.new2", o.p+".json", false)
		}
		_ = all[0].f.Sync()
		for _, o := range all {
			_ = o.f.Close()
		}
	}
	for _, way := range []string{"none", "all at once", "one at a time", "one at a time, rests", "groups", "groups, rests"} {
		dir := t.TempDir()
		c := make(chan one, n)
		var wg sync.WaitGroup
		rest := func(d time.Duration) {
			if len(way) > 5 && way[len(way)-5:] == "rests" {
				time.Sleep(min(4*d, time.Second))
			}
		}
		switch way {
		case "none", "all at once":
		default:
			wg.Go(func() {
				for o := range c {
					begin := time.Now()
					all := []one{o}
					if way[0] == 'g' {
					more:
						for {
							select {
							case x, ok := <-c:
								if !ok {
									break more
								}
								all = append(all, x)
							default:
								break more
							}
						}
						group(all, "two")
					} else {
						whole(o)
					}
					rest(time.Since(begin))
					for _, o := range all {
						after(o)
					}
				}
			})
		}
		begin := time.Now()
		var worst time.Duration
		for i := range n {
			b := time.Now()
			o := one{p: filepath.Join(dir, fmt.Sprint(i))}
			o.f, _ = openData(o.p)
			_ = note.write(o.p+".json", false)
			_, _ = o.f.WriteAt([]byte("x"), 0)
			switch way {
			case "none":
				_ = o.f.Close()
			case "all at once":
				wg.Go(func() { whole(o); after(o) })
			default:
				c <- o
			}
			worst = max(worst, time.Since(b))
		}
		close(c)
		here := time.Since(begin)
		wg.Wait()
		t.Logf("%-22s programs wait %v, at worst %v; safe after %v", way, (here / n).Round(10*time.Microsecond), worst.Round(time.Millisecond), time.Since(begin).Round(time.Millisecond))
	}
	for _, size := range []int{1, 64 << 10, 1 << 20} {
		f, _ := os.Create(filepath.Join(t.TempDir(), "f"))
		var a, b time.Duration
		for range 50 {
			_, _ = f.WriteAt(make([]byte, size), 0)
			x := time.Now()
			_ = flushNoSync(f)
			y := time.Now()
			_ = f.Sync()
			a, b = a+y.Sub(x), b+time.Since(y)
		}
		t.Logf("%d bytes: to the disk %v, and then safe %v", size, a/50, b/50)
		_ = f.Close()
	}
}
