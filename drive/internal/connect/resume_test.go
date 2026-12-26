package connect_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/connect"
	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

// syncBuffer is what procy says, written from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type resumeRig struct {
	t   *testing.T
	s   *fakeserver.Server
	c   *fakeserver.Connect
	a   *auth.Auth
	out *syncBuffer
}

// newResumeRig is a server, an API process and a device that all resume (unless changed), and quick times.
func newResumeRig(t *testing.T) *resumeRig {
	t.Helper()
	if !fakeserver.SessionBuilt() {
		t.Skip("the session module isn't built")
	}
	for _, name := range []string{"PROCY_CREDENTIALS", "RPORT_CREDENTIALS", "PROCY_TOKEN", "PROCY_PROFILE", "PROCY_ORG", "PROCY_END_TO_END", "PROCY_RESUME"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	connect.QuickResume(t)
	s := fakeserver.New(t)
	c := s.Connect(s.API())
	t.Cleanup(c.CloseAll)
	c.Change(func() {
		c.Resume = true
		c.Devices["p1"].Resume = true
	})
	return &resumeRig{t: t, s: s, c: c, a: &auth.Auth{Host: s.URL, From: auth.FromToken, Secret: "session"}, out: &syncBuffer{}}
}

func (r *resumeRig) open(port int) *connect.Stream {
	r.t.Helper()
	conn, _, err := connect.Open(r.t.Context(), r.a, connect.Options{Device: "erp-gateway", Port: port, Out: r.out})
	require.NoError(r.t, err)
	s := conn.(*connect.Stream)
	r.t.Cleanup(func() { _ = s.Close() })
	return s
}

// echo writes and reads back one message.
func echo(t *testing.T, s io.ReadWriter, msg string) {
	t.Helper()
	_, err := s.Write([]byte(msg))
	require.NoError(t, err)
	b := make([]byte, len(msg))
	_, err = io.ReadFull(s, b)
	require.NoError(t, err)
	require.Equal(t, msg, string(b))
}

// A cut of the websocket is a pause: the stream goes on through a new attachment, nothing lost or repeated.
func TestResumeAfterCut(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	require.True(t, s.Resumable())
	echo(t, s, "before")
	r.c.CutAll()
	echo(t, s, "after the cut")
	r.c.CutAll()
	echo(t, s, "after the second")
	require.Equal(t, 2, r.c.ResumeCount())
	q := r.c.ResumeQueries[0]
	require.Equal(t, "conn-1", q.Get("resume_of"))
	require.NotEmpty(t, q.Get("key"))
	require.Equal(t, "p1", q.Get("client_id"))
	for _, h := range r.c.ResumeAuth {
		require.Equal(t, "Bearer session", h, "a sign-in on every attempt")
	}
	require.NoError(t, s.CloseWrite())
	rest, err := io.ReadAll(s)
	require.NoError(t, err)
	require.Empty(t, rest)
	kind, e := s.End()
	require.Equal(t, connect.Closed, kind, e)
	require.NotContains(t, r.out.String(), "paused", "a pause under 3 s says nothing")
}

// The server stops: a pause frame, then the stream goes on; a pause over 3 s says one line, and one when it goes on.
func TestResumePauseSaysLines(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.Change(func() { r.c.ResumeRefuse = "node_updating" })
	r.c.PauseAll("server_stopping")
	require.Eventually(t, func() bool { return strings.Contains(r.out.String(), "paused") }, 5*time.Second, 10*time.Millisecond)
	r.c.Change(func() { r.c.ResumeRefuse = "" })
	echo(t, s, "y")
	require.Eventually(t, func() bool { return strings.Contains(r.out.String(), "continued") }, 5*time.Second, 10*time.Millisecond)
	out := r.out.String()
	require.Contains(t, out, "Connection to erp-gateway paused (server restarting); continuing…\n")
	require.Regexp(t, `Connection to erp-gateway continued after \d+ s\.\n`, out)
	require.Equal(t, 1, strings.Count(out, "paused"))
}

// Many random cuts during transfers both ways: every byte arrives once, in order, and the half-close is kept.
func TestResumeRandomCuts(t *testing.T) {
	r := newResumeRig(t)
	r.c.Change(func() { r.c.NoRecord = true })
	const size = 32 << 20
	var arrived atomic.Int64 // at the target
	gotHash := make(chan [32]byte, 1)
	port := fakeserver.TargetServer(t, func(c *net.TCPConn) {
		go func() {
			_, _ = io.Copy(c, io.LimitReader(rand.NewChaCha8([32]byte{1}), size))
			_ = c.CloseWrite()
		}()
		h := sha256.New()
		_, _ = io.Copy(io.MultiWriter(h, countBytes{&arrived}), c)
		gotHash <- [32]byte(h.Sum(nil))
		time.Sleep(200 * time.Millisecond)
	})
	s := r.open(port)
	stop := make(chan struct{})
	cutterDone := make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				cutterDone <- n
				return
			case <-time.After(time.Duration(2+rand.IntN(15)) * time.Millisecond):
				r.c.CutAll()
				n++
			}
		}
	}()
	go func() {
		_, _ = io.Copy(s, io.LimitReader(rand.NewChaCha8([32]byte{2}), size))
		_ = s.CloseWrite()
	}()
	h := sha256.New()
	_, err := io.Copy(h, s)
	require.NoError(t, err)
	want := sha256.New()
	_, _ = io.Copy(want, io.LimitReader(rand.NewChaCha8([32]byte{1}), size))
	require.Equal(t, want.Sum(nil), h.Sum(nil), "device → procy")
	var sent [32]byte
	// a slow computer makes little progress between the cuts: only a target that gets nothing more is stuck
	for before, got := arrived.Load(), false; !got; {
		select {
		case sent = <-gotHash:
			got = true
		case <-time.After(30 * time.Second):
			now := arrived.Load()
			require.Greater(t, now, before, "nothing arrived for 30 s: the target has %d of %d bytes and not procy's end", now, size)
			before = now
		}
	}
	close(stop)
	cuts := <-cutterDone
	want.Reset()
	_, _ = io.Copy(want, io.LimitReader(rand.NewChaCha8([32]byte{2}), size))
	require.Equal(t, want.Sum(nil), sent[:], "procy → device")
	require.Positive(t, cuts)
	t.Logf("%d cuts, %d attempts to attach", cuts, r.c.ResumeCount())
	_ = s.Close()
	kind, e := s.End()
	require.Equal(t, connect.Closed, kind, e)
}

// "Send, close, then read the whole answer" across cuts in both phases.
func TestResumeHalfClose(t *testing.T) {
	r := newResumeRig(t)
	port := fakeserver.TargetServer(t, func(c *net.TCPConn) {
		b, _ := io.ReadAll(c)
		time.Sleep(50 * time.Millisecond)
		_, _ = c.Write(bytes.ToUpper(b))
		_ = c.CloseWrite()
	})
	s := r.open(port)
	_, err := s.Write([]byte("request"))
	require.NoError(t, err)
	r.c.CutAll()
	require.NoError(t, s.CloseWrite())
	r.c.CutAll()
	b, err := io.ReadAll(s)
	require.NoError(t, err)
	require.Equal(t, "REQUEST", string(b))
}

// The server's end frame is final: never attached again.
func TestResumeEndIsFinal(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.EndAll("access_lost")
	_, err := io.ReadAll(s)
	var e *connect.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, "access_lost", e.Code)
	kind, end := s.End()
	require.Equal(t, connect.Final, kind)
	require.Equal(t, "access_lost", end.Code)
	require.Zero(t, r.c.ResumeCount())
}

// A refusal of an attachment ends the stream: final for access, a lost connection (Passing, so that retry may open a
// new one) when the device no longer holds it or the server can't continue it.
func TestResumeRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(r *resumeRig)
		kind   connect.Kind
		code   string
	}{
		{"no access", func(r *resumeRig) { r.c.Change(func() { r.c.ResumeRefuse = "no_access" }) }, connect.Final, "no_access"},
		{"no access before the upgrade", func(r *resumeRig) {
			r.c.Change(func() { r.c.ResumeRefuse, r.c.ResumeRefuseBefore = "device_paused", true })
		}, connect.Final, "device_paused"},
		{"device restarted", func(r *resumeRig) { r.c.RestartDevice("p1") }, connect.Passing, "resume_unknown"},
		{"server rolled back", func(r *resumeRig) { r.c.Change(func() { r.c.ResumeOld = true }) }, connect.Passing, "resume_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newResumeRig(t)
			s := r.open(fakeserver.EchoServer(t))
			echo(t, s, "x")
			tc.change(r)
			r.c.CutAll()
			_, err := io.ReadAll(s)
			require.Error(t, err)
			kind, e := s.End()
			require.Equal(t, tc.kind, kind, e)
			require.Equal(t, tc.code, e.Code, e.Message)
		})
	}
}

// Attempts that may work later are made until the hold time and 15 s more have passed; then it is a lost connection.
func TestResumeGivesUpAfterHold(t *testing.T) {
	r := newResumeRig(t)
	r.c.Change(func() { r.c.Devices["p1"].HolderOptions.Hold = time.Second })
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.Change(func() { r.c.ResumeRefuse = "server_error" })
	began := time.Now()
	r.c.CutAll()
	_, err := io.ReadAll(s)
	require.Error(t, err)
	took := time.Since(began)
	require.Greater(t, took, time.Second)
	require.Less(t, took, 5*time.Second)
	kind, e := s.End()
	require.Equal(t, connect.Passing, kind)
	require.Contains(t, e.Message, "couldn't be continued within 1 s")
	require.True(t, strings.HasSuffix(e.Message, "."), "a sentence, as other text follows it: %q", e.Message)
	require.Greater(t, r.c.ResumeCount(), 2)
	require.Less(t, r.c.ResumeCount(), 40, "spread out")
}

// Close while paused ends the stream at once, and tells the device with ABORT if it can reach it.
func TestResumeCloseWhilePaused(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	h := r.c.Holder("p1")
	r.c.Change(func() { r.c.ResumeRefuse = "server_error" })
	r.c.CutAll()
	require.Eventually(t, func() bool { return r.c.ResumeCount() > 0 }, 5*time.Second, 5*time.Millisecond)
	r.c.Change(func() { r.c.ResumeRefuse = "" })
	began := time.Now()
	require.NoError(t, s.Close())
	require.Less(t, time.Since(began), 2*time.Second)
	require.Eventually(t, func() bool { n, _ := h.Used(); return n == 0 }, 2*time.Second, 10*time.Millisecond, "the device closed its side")
	kind, e := s.End()
	require.Equal(t, connect.Closed, kind, e)
}

// Close of an attached stream that didn't end both directions sends ABORT.
func TestResumeCloseAborts(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	h := r.c.Holder("p1")
	require.NoError(t, s.Close())
	require.Eventually(t, func() bool { n, _ := h.Used(); return n == 0 }, 2*time.Second, 10*time.Millisecond)
}

// A websocket that falls silent (no pong) is dropped after the silence, and the stream goes on.
func TestResumeSilence(t *testing.T) {
	r := newResumeRig(t)
	connect.SetSilence(400 * time.Millisecond)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.FreezeAll()
	echo(t, s, "after the silence")
	require.Equal(t, 1, r.c.ResumeCount())
}

// After this computer slept, the websocket is checked at once, not after the silence.
func TestResumeAfterSleep(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.FreezeAll()
	began := time.Now()
	connect.Sleep(time.Minute)
	echo(t, s, "awake")
	require.Less(t, time.Since(began), 3*time.Second, "not the 10 s silence")
	require.Equal(t, 1, r.c.ResumeCount())
}

// The device's side reconnects: pause, the device is offline for a moment (tried again), then the stream goes on.
func TestResumeDeviceReconnects(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.Change(func() { r.c.Devices["p1"].Online = false })
	r.c.PauseAll("device_reconnecting")
	time.AfterFunc(300*time.Millisecond, func() { r.c.Change(func() { r.c.Devices["p1"].Online = true }) })
	echo(t, s, "y")
	require.Greater(t, r.c.ResumeCount(), 1)
}

// The connections of one forward share their attempts: after a server restart they all go on, without a storm.
func TestResumeManyStreams(t *testing.T) {
	r := newResumeRig(t)
	port := fakeserver.EchoServer(t)
	d, err := connect.Prepare(t.Context(), r.a, connect.Options{Device: "erp-gateway", Port: port, Out: r.out, Quiet: true})
	require.NoError(t, err)
	var streams []*connect.Stream
	for range 12 {
		s, err := d.Open(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		streams = append(streams, s)
	}
	// The device's side takes a stream as resumable a moment after it opened: until then the server ends it instead
	// of pausing it.
	require.Eventually(t, func() bool { return r.c.Resumable() == 12 }, 5*time.Second, 10*time.Millisecond)
	r.c.Change(func() { r.c.ResumeRefuse = "server_error" })
	r.c.PauseAll("server_stopping")
	time.Sleep(300 * time.Millisecond)
	refused := r.c.ResumeCount()
	r.c.Change(func() { r.c.ResumeRefuse = "" })
	var wg sync.WaitGroup
	for i, s := range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			echo(t, s, strings.Repeat("z", i+1))
		}()
	}
	wg.Wait()
	t.Logf("%d attempts refused in 300 ms by 12 streams", refused)
	require.Less(t, refused, 12*6, "spread out")
	require.Empty(t, r.out.String(), "--quiet")
}

// An old server (no resume in its answer) or an old device (no resume in its answer): nothing of resuming is sent,
// and a cut ends the connection as before.
func TestResumeNotWithOldParts(t *testing.T) {
	for name, change := range map[string]func(c *fakeserver.Connect){
		"old server":     func(c *fakeserver.Connect) { c.Resume = false },
		"old device":     func(c *fakeserver.Connect) { c.Devices["p1"].Resume = false },
		"PROCY_RESUME=0": func(*fakeserver.Connect) {},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResumeRig(t)
			if name == "PROCY_RESUME=0" {
				t.Setenv("PROCY_RESUME", "0")
			}
			r.c.Change(func() { change(r.c) })
			s := r.open(fakeserver.EchoServer(t))
			require.False(t, s.Resumable())
			echo(t, s, "x")
			r.c.Change(func() {
				require.Zero(t, r.c.Offers, "no offer in the hello")
				require.Equal(t, 1, r.c.Hellos)
				for k := range r.c.Queries[0] {
					require.Contains(t, []string{"client_id", "host", "port", "key", "scheme"}, k)
				}
			})
			r.c.CutAll()
			_, err := io.ReadAll(s)
			require.Error(t, err)
			kind, _ := s.End()
			require.Equal(t, connect.Passing, kind)
			require.Zero(t, r.c.ResumeCount())
		})
	}
}

// A device beyond its limits answers without resume: the connection works as before.
func TestResumeDeviceLimits(t *testing.T) {
	r := newResumeRig(t)
	r.c.Change(func() { r.c.Devices["p1"].HolderOptions.Max = 1 })
	port := fakeserver.EchoServer(t)
	first := r.open(port)
	second := r.open(port)
	require.True(t, first.Resumable())
	require.False(t, second.Resumable())
	echo(t, second, "works")
	r.c.Change(func() { require.Equal(t, 2, r.c.Offers) })
}

// A refusal inside TLS (the device's): resume_unknown when the secret or key doesn't match ends the stream. Here
// the device forgot the stream between the server's check and the attachment.
func TestResumeErrorsAreErrors(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	r.c.RestartDevice("p1")
	_, err := s.Write([]byte("lost"))
	_, rerr := io.ReadAll(s)
	require.True(t, err != nil || rerr != nil)
	var e *connect.Error
	require.True(t, errors.As(rerr, &e) || errors.As(err, &e), "an Error: %v %v", err, rerr)
}

// The program ends both directions exactly while the way is down: Close returns promptly and the end is clean when
// every byte written has arrived (only the last acknowledgement is lost).
func TestResumeCleanEndWhileDown(t *testing.T) {
	r := newResumeRig(t)
	s := r.open(fakeserver.EchoServer(t))
	echo(t, s, "x")
	require.NoError(t, s.CloseWrite())
	_, err := io.ReadAll(s)
	require.NoError(t, err)
	r.c.Change(func() { r.c.ResumeRefuse = "server_error" })
	r.c.CutAll()
	began := time.Now()
	require.NoError(t, s.Close())
	require.Less(t, time.Since(began), time.Second)
	kind, e := s.End()
	require.Equal(t, connect.Closed, kind, e)
}

// Bytes written that may not have arrived are waited for a little longer; if they can't be sent, the end isn't
// clean. When the way comes back meanwhile, they arrive and it is.
func TestResumeWrittenBytesAtTheEnd(t *testing.T) {
	for _, back := range []bool{false, true} {
		t.Run(map[bool]string{false: "the way stays down", true: "the way comes back"}[back], func(t *testing.T) {
			r := newResumeRig(t)
			got := make(chan int, 1)
			release := make(chan struct{})
			port := fakeserver.TargetServer(t, func(c *net.TCPConn) {
				_ = c.CloseWrite() // answers nothing, reads later
				<-release
				n, _ := io.Copy(io.Discard, c)
				got <- int(n)
			})
			s := r.open(port)
			_, err := io.ReadAll(s)
			require.NoError(t, err)
			r.c.Change(func() { r.c.ResumeRefuse = "server_error" })
			r.c.FreezeAll() // nothing written now arrives
			_, err = s.Write(bytes.Repeat([]byte("d"), 100<<10))
			require.NoError(t, err)
			require.NoError(t, s.CloseWrite())
			r.c.CutAll()
			close(release)
			if back {
				time.AfterFunc(300*time.Millisecond, func() { r.c.Change(func() { r.c.ResumeRefuse = "" }) })
			}
			began := time.Now()
			require.NoError(t, s.Close())
			require.Less(t, time.Since(began), 2*time.Second)
			kind, e := s.End()
			if back {
				require.Equal(t, connect.Closed, kind, e)
				require.Equal(t, 100<<10, <-got)
				return
			}
			require.Equal(t, connect.Passing, kind)
			require.Contains(t, e.Message, "may not have arrived")
		})
	}
}

// Another key than the device's, named by the server or presented in the handshake of an attachment, is a failed
// attempt: nothing is sent, and the keeper goes on within its time (whoever relays an attachment can present any key,
// so one forged attempt doesn't end the stream). If it gives up then, the end says so, and is final.
func TestResumeWrongKey(t *testing.T) {
	other := "SHA256:" + strings.Repeat("B", 43)
	named := func(r *resumeRig, on bool) {
		r.c.Change(func() {
			r.c.LieKey = ""
			if on {
				r.c.LieKey = other
			}
		})
	}
	presented := func(r *resumeRig, on bool) { r.c.Change(func() { r.c.ResumeImpostor = on }) }
	for _, tc := range []struct {
		name string
		set  func(r *resumeRig, on bool)
		says string
	}{
		{"named by the server", named, "The server named another key for erp-gateway than before"},
		{"presented in the handshake", presented, "didn't prove the device's key"},
	} {
		t.Run(tc.name+", then the right one again", func(t *testing.T) {
			r := newResumeRig(t)
			s := r.open(fakeserver.EchoServer(t))
			echo(t, s, "x")
			tc.set(r, true)
			r.c.CutAll()
			require.Eventually(t, func() bool { return r.c.ResumeCount() >= 3 }, 10*time.Second, 5*time.Millisecond)
			tc.set(r, false)
			echo(t, s, "goes on")
			require.NoError(t, s.Close())
			kind, e := s.End()
			require.Equal(t, connect.Closed, kind, e)
		})
		t.Run(tc.name+" until the end", func(t *testing.T) {
			r := newResumeRig(t)
			r.c.Change(func() { r.c.Devices["p1"].HolderOptions.Hold = time.Second })
			s := r.open(fakeserver.EchoServer(t))
			echo(t, s, "x")
			tc.set(r, true)
			r.c.CutAll()
			_, err := io.ReadAll(s)
			require.Error(t, err)
			kind, e := s.End()
			require.Equal(t, connect.Final, kind, e)
			require.Equal(t, "wrong_key", e.Code, e.Message)
			require.Contains(t, e.Message, "couldn't be continued within 1 s")
			require.Contains(t, e.Message, tc.says)
			require.Greater(t, r.c.ResumeCount(), 2, "tried again")
		})
	}
}

// A handshake of an attachment that breaks on its way is tried again.
func TestResumeHandshake(t *testing.T) {
	t.Run("cut in the handshake", func(t *testing.T) {
		r := newResumeRig(t)
		s := r.open(fakeserver.EchoServer(t))
		echo(t, s, "x")
		r.c.Change(func() { r.c.ResumeCutHandshake = 2 })
		r.c.CutAll()
		echo(t, s, "after two broken handshakes")
		require.GreaterOrEqual(t, r.c.ResumeCount(), 3)
		require.NoError(t, s.Close())
		kind, e := s.End()
		require.Equal(t, connect.Closed, kind, e)
	})
}

// Every resumable stream ends, and gives its memory back: also one dropped at once, without a byte.
func TestResumeBudgetGivenBack(t *testing.T) {
	r := newResumeRig(t)
	port := fakeserver.EchoServer(t)
	d, err := connect.Prepare(t.Context(), r.a, connect.Options{Device: "erp-gateway", Port: port, Quiet: true})
	require.NoError(t, err)
	before := runtime.NumGoroutine()
	n := 2000
	if testing.Short() {
		n = 200
	}
	var wg sync.WaitGroup
	work := make(chan int)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				s, err := d.Open(t.Context())
				if !assert.NoError(t, err) {
					continue
				}
				assert.True(t, s.Resumable())
				switch i % 3 {
				case 0: // dropped before it was used
				case 1:
					echo(t, s, "x")
				case 2:
					_ = s.CloseWrite() // and dropped at once: FIN and ABORT
				}
				_ = s.Close()
			}
		}()
	}
	for i := range n {
		work <- i
	}
	close(work)
	wg.Wait()
	require.Eventually(t, func() bool { return connect.BudgetUsed() == 0 }, 10*time.Second, 10*time.Millisecond,
		"budget held: %d", connect.BudgetUsed())
	require.Eventually(t, func() bool { return runtime.NumGoroutine() < before+20 }, 10*time.Second, 10*time.Millisecond,
		"goroutines: %d, before %d", runtime.NumGoroutine(), before)
	require.Eventually(t, func() bool { used, _ := r.c.Holder("p1").Used(); return used == 0 }, 10*time.Second,
		10*time.Millisecond, "the device holds no stream")
}

// The process may end right after Close: the device has been told by then (ABORT went out), so that it doesn't hold
// the stream and its target's connection for its hold time.
func TestResumeCloseThenExit(t *testing.T) {
	r := newResumeRig(t)
	port := fakeserver.EchoServer(t)
	for i := range 20 {
		s := r.open(port)
		echo(t, s, "x")
		if i%2 == 1 {
			_ = s.CloseWrite() // half done: still ABORT
		}
		require.NoError(t, s.Close())
		connect.ExitNow(s)
		require.Eventually(t, func() bool { used, _ := r.c.Holder("p1").Used(); return used == 0 }, 3*time.Second,
			10*time.Millisecond, "the device holds no stream (%d)", i)
	}
}

// countBytes counts what is written to it.
type countBytes struct{ n *atomic.Int64 }

func (c countBytes) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return len(p), nil
}
