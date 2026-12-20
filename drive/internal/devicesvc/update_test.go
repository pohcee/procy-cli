package devicesvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fetchWith serves answers in turn (the last one again and again), with a clock that only the pauses move.
func fetchWith(t *testing.T, tls bool, codes ...int) (tries int, err error) {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		code := codes[min(tries, len(codes)-1)]
		tries++
		w.WriteHeader(code)
		_, _ = w.Write([]byte("#!/bin/sh\necho update\n"))
	})
	var srv *httptest.Server
	if tls {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	clock := time.Unix(0, 0)
	f := &Fetcher{
		Client: &http.Client{}, // the system's roots: the test server's certificate isn't trusted
		Sleep:  func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil },
		now:    func() time.Time { return clock },
	}
	s := Host
	file, cleanup, err := f.Fetch(context.Background(), s, srv.URL+"/pairing/update", "rport-update.sh")
	if err == nil {
		b, _ := os.ReadFile(file)
		require.Equal(t, "#!/bin/sh\necho update\n", string(b))
		cleanup()
		_, statErr := os.Stat(filepath.Dir(file))
		require.True(t, os.IsNotExist(statErr), "cleanup deletes the folder")
	}
	require.LessOrEqual(t, clock.Sub(time.Unix(0, 0)), 75*time.Second, "at most 75 s")
	return tries, err
}

func TestUpdateFetchRetries(t *testing.T) {
	tries, err := fetchWith(t, false, 503, 502, 200)
	require.NoError(t, err)
	require.Equal(t, 3, tries)
	for _, code := range []int{408, 500, 504} {
		tries, err = fetchWith(t, false, code, 200)
		require.NoError(t, err)
		require.Equal(t, 2, tries, code)
	}
	for _, code := range []int{404, 429, 403} {
		tries, err = fetchWith(t, false, code)
		require.ErrorContains(t, err, "try 1")
		require.Equal(t, 1, tries, code)
	}
	tries, err = fetchWith(t, false, 503)
	require.Error(t, err)
	require.LessOrEqual(t, tries, 8)
	require.GreaterOrEqual(t, tries, 4)

	_, err = fetchWith(t, true, 200)
	require.ErrorContains(t, err, "try 1", "a certificate error isn't tried again")

	// A server that can't be reached is tried again
	clock := time.Unix(0, 0)
	n := 0
	f := &Fetcher{Client: &http.Client{}, now: func() time.Time { return clock },
		Sleep: func(_ context.Context, d time.Duration) error { clock = clock.Add(d); n++; return nil }}
	_, _, err = f.Fetch(context.Background(), Host, "http://127.0.0.1:1/pairing/update", "x")
	require.Error(t, err)
	require.Positive(t, n)
}

// A guard, not a proof: procy service never writes the client or procy; the supervised updater does.
func TestUpdateNoSwapHere(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	more, err := filepath.Glob("../cli/service*.go")
	require.NoError(t, err)
	forbidden := regexp.MustCompile(`os\.(Rename|Link|Symlink|Chmod|Chown)\(|(WriteFile|Create|OpenFile)\([^)]*(Client|ProcyBin|procy_bin|rport\.exe|bin/rport|bin/procy)`)
	for _, f := range append(files, more...) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		require.Empty(t, forbidden.FindAllString(string(b), -1), f)
	}
}

func scriptServer(t *testing.T, body string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	t.Cleanup(srv.Close)
	return srv.URL
}
