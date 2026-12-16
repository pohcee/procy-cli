package cache

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestTiming(t *testing.T) {
	const n = 1000
	for _, load := range []int{0, 4} { // other programs that sync
		for _, k := range []int{1, 2, 4, 64} {
			w := newWorld(t, nil)
			w.c.syncs = make(chan struct{}, k)
			stop := make(chan struct{})
			var wg sync.WaitGroup
			dir := t.TempDir()
			for i := range load {
				wg.Go(func() {
					for {
						select {
						case <-stop:
							return
						default:
							_ = (&info{Name: "x"}).write(filepath.Join(dir, fmt.Sprint(i)), true)
						}
					}
				})
			}
			begin := time.Now()
			var worst time.Duration
			for i := range n {
				b := time.Now()
				h, err := w.c.Open(fmt.Sprint("f", i), nil, true, "")
				must(t, err)
				w.put(h, 0, "xx")
				h.Close()
				worst = max(worst, time.Since(b))
			}
			here := time.Since(begin)
			for left := 1; left > 0; time.Sleep(10 * time.Millisecond) {
				left, _ = w.c.Unsaved()
			}
			t.Logf("%d others, %d at once: a program waits %v for a file, at worst %v; saved %v for each", load, k,
				(here / n).Round(10*time.Microsecond), worst.Round(time.Millisecond), (time.Since(begin) / n).Round(10*time.Microsecond))
			close(stop)
			wg.Wait()
		}
	}
}
