package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// For now: what the steps of a small save take on this system, alone and beside others that sync.
func TestTiming(t *testing.T) {
	dir := t.TempDir()
	const n = 100
	for _, others := range []int{0, 3, 8} {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for i := range others {
			wg.Go(func() {
				for k := 0; ; k++ {
					select {
					case <-stop:
						return
					default:
					}
					p := filepath.Join(dir, fmt.Sprint("o", i))
					_ = (&info{Name: "x"}).write(p, true)
				}
			})
		}
		steps := map[string]time.Duration{}
		step := func(name string, do func()) {
			begin := time.Now()
			do()
			steps[name] += time.Since(begin)
		}
		for i := range n {
			p := filepath.Join(dir, fmt.Sprint(others, "f", i))
			var f *os.File
			step("open", func() { f, _ = openData(p) })
			step("sparse", func() { makeSparse(f) })
			step("jot", func() { _ = (&info{Name: "x"}).write(p+".json", false) })
			step("write", func() { _, _ = f.WriteAt([]byte("x"), 0) })
			step("sync", func() { _ = f.Sync() })
			step("close", func() { _ = f.Close() })
			step("store", func() { _ = (&info{Name: "x"}).write(p+".json", true) })
		}
		close(stop)
		wg.Wait()
		for name, d := range steps {
			t.Logf("%d others: %-6s %v", others, name, (d / n).Round(10*time.Microsecond))
		}
	}
}
