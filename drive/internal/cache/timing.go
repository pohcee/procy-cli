package cache

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// For now: where the time goes on Windows.
var (
	ticksMu sync.Mutex
	ticks   = map[string][2]time.Duration{}
)

func tick(name string) func() {
	begin := time.Now()
	return func() {
		d := time.Since(begin)
		ticksMu.Lock()
		t := ticks[name]
		ticks[name] = [2]time.Duration{t[0] + d, t[1] + 1}
		ticksMu.Unlock()
	}
}

func tickText() (all []string) {
	ticksMu.Lock()
	defer ticksMu.Unlock()
	for k, t := range ticks {
		all = append(all, fmt.Sprintf("%-16s %5d times, %8v each, %v", k, int(t[1]), (t[0] / t[1]).Round(10*time.Microsecond), t[0].Round(time.Millisecond)))
	}
	sort.Strings(all)
	ticks = map[string][2]time.Duration{}
	return all
}
