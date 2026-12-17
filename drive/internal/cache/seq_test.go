package cache

import (
	"testing"
	"time"
)

// The clock may have been wrong before, or be wrong now: newer notes still have higher numbers.
func TestClockGoesBack(t *testing.T) {
	later := time.Now().Add(1000 * time.Hour).UnixNano()
	dir := t.TempDir()
	w := newWorld(t, func(o *Options) { o.Dir, o.SaveAfter = dir, time.Hour })
	w.c.seq.Store(later)
	w.write("f", "one")
	w.c.Close()
	w = newWorld(t, func(o *Options) { o.Dir = dir })
	if n := w.c.next(); n <= later {
		t.Fatal(n, later)
	}
}
