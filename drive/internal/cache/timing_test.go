package cache

import (
	"fmt"
	"os"
	"testing"
	"time"
)

func TestTiming(t *testing.T) {
	for _, dir := range []string{"", "D:\\"} {
		if dir != "" {
			if _, err := os.Stat(dir); err != nil {
				continue
			}
			t.Setenv("TMP", dir)
		}
		t.Log("in", os.TempDir())
		w := newWorld(t, nil)
		begin := time.Now()
		for i := range 2000 {
			done := tick("program: open")
			h, err := w.c.Open(fmt.Sprint("f", i), nil, true, "")
			must(t, err)
			done()
			done = tick("program: write")
			w.put(h, 0, "xx")
			done()
			done = tick("program: close")
			h.Close()
			done()
			if i%500 == 499 {
				n, _ := w.c.Unsaved()
				t.Logf("%d written after %v, %d not saved", i+1, time.Since(begin).Round(time.Millisecond), n)
				for _, s := range tickText() {
					t.Log("   ", s)
				}
			}
		}
		for {
			n, _ := w.c.Unsaved()
			t.Logf("after %v, %d not saved", time.Since(begin).Round(time.Millisecond), n)
			for _, s := range tickText() {
				t.Log("   ", s)
			}
			if n == 0 {
				break
			}
			time.Sleep(10 * time.Second)
		}
	}
}
