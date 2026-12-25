package again

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var (
	errAway  = errors.New("away")
	errFinal = errors.New("final")
)

func passing(err error, _ bool) (bool, time.Duration) { return errors.Is(err, errAway), 0 }

func TestDoTriesAgainUntilItWorks(t *testing.T) {
	t.Setenv("PROCY_TEST_QUICK", "1")
	tries, said := 0, 0
	err := Policy{Limit: 5 * time.Second, Passing: passing, Waiting: func(error, time.Duration) { said++ }}.Do(context.Background(),
		func(context.Context) error {
			tries++
			if tries < 4 {
				return errAway
			}
			return nil
		})
	require.NoError(t, err)
	require.Equal(t, 4, tries)
	require.Equal(t, 1, said, "one line, once")
}

func TestDoStopsAtAFinalError(t *testing.T) {
	t.Setenv("PROCY_TEST_QUICK", "1")
	tries := 0
	err := Policy{Limit: 5 * time.Second, Passing: passing}.Do(context.Background(), func(context.Context) error {
		tries++
		if tries == 1 {
			return errAway
		}
		return errFinal
	})
	require.ErrorIs(t, err, errFinal)
	require.Equal(t, 2, tries)
}

func TestDoStopsAtTheLimit(t *testing.T) {
	t.Setenv("PROCY_TEST_QUICK", "1")
	began := time.Now()
	err := Policy{Limit: 300 * time.Millisecond, Passing: passing}.Do(context.Background(), func(context.Context) error { return errAway })
	require.ErrorIs(t, err, errAway)
	require.Less(t, time.Since(began), 2*time.Second)
	require.GreaterOrEqual(t, time.Since(began), 250*time.Millisecond)
}

func TestDoOff(t *testing.T) {
	tries := 0
	err := Policy{Passing: passing}.Do(context.Background(), func(context.Context) error { tries++; return errAway })
	require.ErrorIs(t, err, errAway)
	require.Equal(t, 1, tries)
}

func TestDoShorterLimitForTheFirstError(t *testing.T) {
	t.Setenv("PROCY_TEST_QUICK", "1")
	tries := 0
	err := Policy{Limit: time.Minute, Passing: func(error, bool) (bool, time.Duration) { return true, -1 }}.Do(context.Background(),
		func(context.Context) error { tries++; return errAway })
	require.ErrorIs(t, err, errAway)
	require.Equal(t, 1, tries, "a negative first limit: no wait")
}

func TestDoCtrlC(t *testing.T) {
	t.Setenv("PROCY_TEST_QUICK", "")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	began := time.Now()
	err := Policy{Limit: time.Minute, Passing: passing}.Do(ctx, func(context.Context) error { return errAway })
	require.ErrorIs(t, err, errAway)
	require.Less(t, time.Since(began), time.Second)
}

func TestPauseHasJitter(t *testing.T) {
	t.Setenv("PROCY_TEST_QUICK", "")
	seen := map[time.Duration]bool{}
	for range 50 {
		p := Pause(0)
		require.GreaterOrEqual(t, p, 500*time.Millisecond)
		require.Less(t, p, 1500*time.Millisecond)
		seen[p] = true
	}
	require.Greater(t, len(seen), 10)
	for range 50 {
		p := Pause(20)
		require.GreaterOrEqual(t, p, 4*time.Second)
		require.Less(t, p, 12*time.Second)
	}
}

func TestWait(t *testing.T) {
	t.Setenv("RPORT_CONNECT_WAIT", "")
	for v, want := range map[string]time.Duration{"": DefaultWait, "0": 0, "off": 0, "2.5": 2500 * time.Millisecond, "90": 90 * time.Second} {
		t.Setenv(Env, v)
		got, set, err := Wait()
		require.NoError(t, err, v)
		require.Equal(t, want, got, v)
		require.Equal(t, v != "", set, v)
	}
	t.Setenv(Env, "soon")
	_, _, err := Wait()
	require.Error(t, err)
	t.Setenv(Env, "")
	t.Setenv("RPORT_CONNECT_WAIT", "5")
	got, _, _ := Wait()
	require.Equal(t, 5*time.Second, got)
}
