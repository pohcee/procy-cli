package connect

import (
	"sync"
	"testing"
	"time"
)

// QuickResume shortens the times of resuming for a test.
func QuickResume(t testing.TB) {
	old := timesNow.Load()
	timesNow.Store(&times{ping: 100 * time.Millisecond, silence: 10 * time.Second, beyondHold: 300 * time.Millisecond,
		firstTry: 20 * time.Millisecond, maxTry: 100 * time.Millisecond, quietPause: 200 * time.Millisecond, closeWait: time.Second,
		ackGrace: 200 * time.Millisecond, dataWait: time.Second, abortFlush: 500 * time.Millisecond,
		watchEvery: 50 * time.Millisecond, sleptOver: time.Second, probeWait: 300 * time.Millisecond})
	t.Cleanup(func() {
		timesNow.Store(old)
		setWall(0)
	})
}

// SetSilence sets the silence after which a resumable stream's websocket counts as dead.
func SetSilence(d time.Duration) {
	t := *timesNow.Load()
	t.silence = d
	timesNow.Store(&t)
}

var wallShift struct {
	sync.Mutex
	d time.Duration
}

func setWall(d time.Duration) {
	wallShift.Lock()
	wallShift.d = d
	wallShift.Unlock()
}

func init() {
	wallNow = func() time.Time {
		wallShift.Lock()
		defer wallShift.Unlock()
		return time.Now().Add(wallShift.d)
	}
}

// Sleep moves the wall clock ahead, as a computer that slept for d.
func Sleep(d time.Duration) {
	wallShift.Lock()
	wallShift.d += d
	wallShift.Unlock()
}

// BudgetUsed is the memory that resumable streams of this process hold now.
func BudgetUsed() int64 { return dialBudget.Used() }

// ExitNow closes the stream's websocket at once, as the end of the process does.
func ExitNow(s *Stream) { _ = s.keep.current().ws.NetConn().Close() }

// ForgetLinks makes this program one that has no direct links yet, as a new procy.
func ForgetLinks(t testing.TB) {
	forget := func() {
		directs.Lock()
		defer directs.Unlock()
		for k, l := range directs.links {
			l.Close()
			delete(directs.links, k)
		}
	}
	forget()
	t.Cleanup(forget)
}
