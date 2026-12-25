package connect

// A laptop that sleeps: the timers of a websocket count only the time awake (Go's monotonic clock stands still
// during a sleep on Linux and macOS), so a path that died while this computer slept would be seen only 20 s after it
// woke up. The wall clock jumps instead: when it ran ahead of the monotonic clock by more than a few seconds, every
// resumable stream checks its websocket at once (a ping that must be answered within a few seconds), and a paused
// one tries to attach at once.

import (
	"sync"
	"time"
)

// wallNow is the wall clock; tests move it.
var wallNow = time.Now

var watching struct {
	mu      sync.Mutex
	keepers map[*keeper]bool
	running bool
}

func watch(k *keeper) {
	watching.mu.Lock()
	defer watching.mu.Unlock()
	if watching.keepers == nil {
		watching.keepers = map[*keeper]bool{}
	}
	watching.keepers[k] = true
	if !watching.running {
		watching.running = true
		go watchSleep()
	}
}

func unwatch(k *keeper) {
	watching.mu.Lock()
	defer watching.mu.Unlock()
	delete(watching.keepers, k)
}

// watchSleep runs while there are streams to watch.
func watchSleep() {
	wall, mono := wallNow().Round(0), time.Now()
	for {
		time.Sleep(tm().watchEvery)
		watching.mu.Lock()
		if len(watching.keepers) == 0 {
			watching.running = false
			watching.mu.Unlock()
			return
		}
		all := make([]*keeper, 0, len(watching.keepers))
		for k := range watching.keepers {
			all = append(all, k)
		}
		watching.mu.Unlock()
		w, m := wallNow().Round(0), time.Now()
		if w.Sub(wall)-m.Sub(mono) > tm().sleptOver {
			for _, k := range all {
				k.awake(tm().probeWait)
			}
		}
		wall, mono = w, m
	}
}
