package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/stretchr/testify/require"
)

func TestStorageCapabilities(t *testing.T) {
	out := ok(t, "storage", "capabilities")
	var c storage.HelperCapabilities
	require.NoError(t, json.Unmarshal([]byte(out), &c))
	require.Equal(t, storage.HelperVersion, c.Version)
	require.Equal(t, Version, c.Procy)
	require.NotNil(t, c.Features)
	for _, f := range c.Features {
		require.Equal(t, "drive", f)
	}
	fails(t, "takes no arguments", "storage", "capabilities", "x")
	fails(t, "takes no arguments", "storage", "drive", "x")
	require.NotContains(t, ok(t, "help"), "capabilities", "not for people")
	require.NotContains(t, ok(t, "help", "storage"), "capabilities")
}

func TestStorageCommands(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	var mu sync.Mutex
	var posted []string
	answer := func(w http.ResponseWriter, body string) { _, _ = w.Write([]byte(`{"data":` + body + `}`)) }
	s.Mux.HandleFunc("/api/v1/storage/locations", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, `[{"id":"l1","name":"Archive","bucket":"example-archive","prefix":"procy/","access":"key"}]`)
	})
	s.Mux.HandleFunc("/api/v1/storage", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, `{"copies":[{"id":"cp1","client_id":"c1","client_name":"nas","location_name":"Archive","prefix":"nas/exports/",
			"source_path":"D:\\Exports","direction":"upload","status":{"state":"held","copy":{"state":"held","held_reason":"too_many_deletes"}}}],
			"drives":[{"id":"dr1","client_id":"c1","client_name":"nas","location_name":"Archive","mount":"Z:",
			"status":{"state":"mounted","drive":{"state":"mounted","unsaved_files":3}}}]}`)
	})
	s.Mux.HandleFunc("/api/v1/clients/c1/storage/copies", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, `[{"id":"cp1","location_id":"l1","direction":"both","source_path":"/srv/data"}]`)
	})
	s.Mux.HandleFunc("/api/v1/clients/c1/storage/drives", func(w http.ResponseWriter, _ *http.Request) { answer(w, `[]`) })
	s.Mux.HandleFunc("/api/v1/clients/c1/storage/copies/cp1/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		posted = append(posted, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	out := ok(t, "storage", "locations")
	require.Contains(t, out, "Archive  example-archive  procy/  key     l1")
	require.Contains(t, ok(t, "storage", "locations", "--json"), `"bucket": "example-archive"`)

	out = ok(t, "storage", "list")
	require.Contains(t, out, `copy   nas     D:\Exports  Archive:nas/exports  held (too many deletes)     cp1`)
	require.Contains(t, out, "drive  nas     Archive     Z:                   mounted, 3 files to upload  dr1")
	var all struct{ Copies, Drives []map[string]any }
	require.NoError(t, json.Unmarshal([]byte(ok(t, "storage", "list", "--json")), &all))
	require.Len(t, all.Copies, 1)
	require.Len(t, all.Drives, 1)

	out = ok(t, "storage", "list", "nas")
	require.Contains(t, out, "/srv/data  ⇄ l1")
	require.Contains(t, out, "c1") // the device's id: its list doesn't name it

	for _, action := range []string{"run", "pause", "resume", "continue"} {
		require.Contains(t, ok(t, "storage", action, "cp1"), "Copy cp1")
	}
	mu.Lock()
	require.Equal(t, "POST /api/v1/clients/c1/storage/copies/cp1/run,POST /api/v1/clients/c1/storage/copies/cp1/pause,"+
		"POST /api/v1/clients/c1/storage/copies/cp1/resume,POST /api/v1/clients/c1/storage/copies/cp1/continue", strings.Join(posted, ","))
	mu.Unlock()
	fails(t, "There is no copy nope", "storage", "run", "nope")
	fails(t, "Which copy?", "storage", "run")
	fails(t, "Unknown command: procy storage frob", "storage", "frob")
	require.Contains(t, ok(t, "storage", "--help"), "Cloud storage")
	require.Contains(t, ok(t, "help", "storage"), "continue COPY")
}

func TestStorageOnAnOldServer(t *testing.T) {
	s, _ := setup(t)
	signIn(t, s)
	fails(t, "has no cloud storage", "storage", "locations")
}
