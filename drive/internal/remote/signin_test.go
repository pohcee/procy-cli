package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/fakeserver"
)

type person struct {
	mu       sync.Mutex
	signIns  []Typed
	prompts  [][]string
	hostKey  bool
	asked    []string
	slowness time.Duration
}

func (p *person) say(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, fmt.Sprintf(format, args...))
}

func (p *person) SignIn(ctx context.Context, q SignIn) (Typed, error) {
	p.say("sign in %s %s %s", q.Username, q.Reason, q.Said)
	select {
	case <-time.After(p.slowness):
	case <-ctx.Done():
		return Typed{}, ctx.Err()
	}
	if len(p.signIns) == 0 {
		return Typed{}, ErrNobody
	}
	a := p.signIns[0]
	p.signIns = p.signIns[1:]
	return a, nil
}

func (p *person) Prompt(_ context.Context, q Prompt) ([]string, error) {
	p.say("prompt %s %v", q.Instruction, q.Questions)
	a := p.prompts[0]
	p.prompts = p.prompts[1:]
	return a, nil
}

func (p *person) HostKey(_ context.Context, q HostKey) (bool, error) {
	p.say("host key %s %s", q.Old, q.New)
	return p.hostKey, nil
}

func (p *person) Tell(string) {}

type reply struct {
	Type, Username, Password, Fingerprint string
	Answers                               []string
	Skip                                  bool
}

func ask(t *testing.T, c *fakeserver.Conn, frame map[string]any) reply {
	t.Helper()
	var r reply
	if c.JSON(frame) != nil || c.Receive(&r) != nil {
		return reply{}
	}
	return r
}

func TestSignInWithTypedPassword(t *testing.T) {
	s := fakeserver.New(t)
	var tries []string
	s.SignIn = func(c *fakeserver.Conn, o fakeserver.Open) error {
		if o.Password != "" {
			t.Error("the password is in the first frame")
		}
		_ = c.JSON(map[string]any{"type": "status", "stage": "connecting"})
		r := ask(t, c, map[string]any{"type": "auth_required", "username": "user", "reason": "none_saved", "can_save": true})
		for tries = append(tries, r.Password); r.Password != "right"; tries = append(tries, r.Password) {
			if r = ask(t, c, map[string]any{"type": "auth_required", "username": "user", "reason": "refused", "said": "no\x1b[31m"}); r.Type == "" {
				return errors.New("gone")
			}
		}
		return nil
	}
	p := &person{signIns: []Typed{{Password: "wrong"}, {Password: "right"}}}
	c := start(t, s, func(o *Options) { o.Asker = p })
	reach(t, c, Connected)
	s.Settled(func() {})
	if !slices.Equal(tries, []string{"wrong", "right"}) || p.asked[1] != "sign in user refused no[31m" {
		t.Fatalf("%q %q", tries, p.asked)
	}
	// It is used again after a break, without asking.
	s.Cut()
	for s.Opened.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	s.Settled(func() {})
	if !slices.Equal(tries, []string{"wrong", "right", "right"}) || len(p.asked) != 2 {
		t.Fatalf("%q %q", tries, p.asked)
	}
}

// A refused sign-in isn't repeated: that could lock the account.
func TestRefusedSignInIsNotRepeated(t *testing.T) {
	s := fakeserver.New(t)
	tries := make(chan fakeserver.Open, 100)
	right := "right"
	s.SignIn = func(c *fakeserver.Conn, o fakeserver.Open) error {
		tries <- o
		if o.Password == right {
			return nil
		}
		r := ask(t, c, map[string]any{"type": "auth_required", "username": "user", "reason": "refused"})
		if r.Password == right {
			return nil
		}
		return errors.New("over")
	}
	p := &person{signIns: []Typed{{Username: "user", Password: "right"}}}
	c := start(t, s, func(o *Options) { o.Asker = p })
	reach(t, c, Connected)
	<-tries
	s.Cut()
	if o := <-tries; o.Password != "right" { // the saved one was refused, so it isn't tried again
		t.Fatalf("%+v", o)
	}
	reach(t, c, Connected)
	right = "another"
	s.Cut()
	st := reach(t, c, Stopped)
	var e *ConnectError
	if !errors.As(st.Err, &e) || e.Code != CodeSignIn {
		t.Fatal(st.Err)
	}
	<-tries
	time.Sleep(200 * time.Millisecond)
	if len(tries) != 0 {
		t.Fatal("tried again")
	}
	if _, err := c.Stat(t.Context(), "f"); !errors.Is(err, ErrOffline) {
		t.Fatal(err)
	}
	// A person comes.
	p.signIns = []Typed{{Password: "another"}}
	c.Retry(p)
	reach(t, c, Connected)
}

func TestErrorsThatStop(t *testing.T) {
	for code, stops := range map[string]bool{
		"sign_in_failed": true, "credential_not_found": true, "credential_wrong_address": true, "host_key_rejected": true,
		"insecure_server": true, "device_refuses": true, "ERR_CODE_DEVICE_REFUSES_SERVER": true, "device_offline": false, "server_updating": false, "share_not_found": false, "internal": false,
	} {
		s := fakeserver.New(t)
		s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
			_ = c.JSON(map[string]string{"type": "error", "code": code, "message": "because\x07"})
			return errors.New("over")
		}
		c := start(t, s, nil)
		var st State
		for st.Err == nil {
			st, _ = c.State()
		}
		if (st.Phase == Stopped) != stops || st.Err.Error() != "because" {
			t.Errorf("%s: %+v", code, st)
		}
	}
}

func TestOneTimeCodesAndPassphrases(t *testing.T) {
	s := fakeserver.New(t)
	var got []reply
	s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
		got = append(got,
			ask(t, c, map[string]any{"type": "prompt", "key_id": 7, "can_skip": true, "prompts": []any{map[string]any{"text": "Passphrase"}}}),
			ask(t, c, map[string]any{"type": "prompt", "instruction": "Second factor", "prompts": []any{map[string]any{"text": "Code", "echo": true}}}))
		if got[len(got)-1].Type == "" {
			return errors.New("gone")
		}
		return nil
	}
	p := &person{prompts: [][]string{{"phrase"}, {"123456"}}}
	c := start(t, s, func(o *Options) { o.Asker = p })
	reach(t, c, Connected)
	s.Settled(func() {})
	if got[0].Answers[0] != "phrase" || got[1].Answers[0] != "123456" {
		t.Fatalf("%+v", got)
	}
	s.Cut()
	st := reach(t, c, Stopped) // the code needs a person
	s.Settled(func() {})
	if len(got) != 4 || got[2].Answers[0] != "phrase" || got[3].Type != "" {
		t.Fatalf("%+v %v", got, st.Err)
	}
	// Skipped.
	p.prompts = [][]string{{"1"}}
	c.d.known = remembered{}
	p.prompts = [][]string{nil, {"1"}}
	c.Retry(p)
	reach(t, c, Connected)
	s.Settled(func() {})
	if !got[4].Skip {
		t.Fatalf("%+v", got[4])
	}
}

func TestChangedHostKey(t *testing.T) {
	for _, accept := range []bool{true, false} {
		s := fakeserver.New(t)
		var got reply
		s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
			got = ask(t, c, map[string]any{"type": "host_key_changed", "old_fingerprint": "SHA256:old", "new_fingerprint": "SHA256:new", "can_accept": true})
			if got.Type == "" {
				return errors.New("gone")
			}
			return nil
		}
		p := &person{hostKey: accept}
		c := start(t, s, func(o *Options) { o.Asker = p })
		if !accept {
			reach(t, c, Stopped)
			continue
		}
		reach(t, c, Connected)
		s.Settled(func() {})
		if got.Fingerprint != "SHA256:new" || p.asked[0] != "host key SHA256:old SHA256:new" {
			t.Fatalf("%+v %q", got, p.asked)
		}
	}
}

// The server gives up while the person still thinks.
func TestServerGivesUp(t *testing.T) {
	s := fakeserver.New(t)
	s.SignIn = func(c *fakeserver.Conn, _ fakeserver.Open) error {
		_ = c.JSON(map[string]any{"type": "auth_required", "reason": "none_saved"})
		_ = c.JSON(map[string]string{"type": "error", "code": "sign_in_failed", "message": "Nobody answered."})
		return errors.New("over")
	}
	c := start(t, s, func(o *Options) { o.Asker = &person{slowness: time.Minute} })
	if st := reach(t, c, Stopped); st.Err.Error() != "Nobody answered." {
		t.Fatal(st.Err)
	}
}

func TestAuthorization(t *testing.T) {
	s := fakeserver.New(t)
	var mu sync.Mutex
	status, seen := 0, ""
	s.Auth = func(r *http.Request) int {
		mu.Lock()
		defer mu.Unlock()
		seen = r.Header.Get("Authorization")
		if strings.Contains(r.URL.String(), "secret") {
			t.Error("the token is in the address")
		}
		return status
	}
	c := start(t, s, func(o *Options) {
		o.Header = func(context.Context) (http.Header, error) {
			return http.Header{"Authorization": {"Bearer secret"}}, nil
		}
	})
	reach(t, c, Connected)
	mu.Lock()
	if seen != "Bearer secret" {
		t.Fatal(seen)
	}
	status = 401
	mu.Unlock()
	s.Cut()
	st := reach(t, c, Stopped)
	if strings.Contains(st.Err.Error(), "secret") {
		t.Fatal(st.Err)
	}
	for code, want := range map[int]string{429: "busy", 404: "drives_unavailable"} {
		mu.Lock()
		status = code
		mu.Unlock()
		c.Retry(nil)
		var e *ConnectError
		for !errors.As(st.Err, &e) || e.Code != want {
			time.Sleep(time.Millisecond)
			st, _ = c.State()
		}
		if st.Phase == Stopped {
			t.Error(code, st)
		}
	}
}

// An older server passes the device's own refusal on as it is: it stops, and says what it means.
func TestDeviceRefusesOnAnOlderServer(t *testing.T) {
	e := judge("target_unreachable", "procy-refused: server")
	if e.Code != CodeDeviceRefuses || !e.Stop || e.Message != "The device doesn't accept connections made by the Procy server (its [connections] accept_from_server setting)." {
		t.Errorf("%+v", e)
	}
}
