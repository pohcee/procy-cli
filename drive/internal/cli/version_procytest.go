//go:build procytest

package cli

// For test/run.sh only, never in a release, which is built with its version (build.sh): the version is that of
// package.json here.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
)

func init() {
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "package.json")) //nolint:gosec // G304: our own file
	var p struct {
		Version string `json:"version"`
	}
	if Version == "dev" && err == nil && json.Unmarshal(b, &p) == nil && p.Version != "" {
		Version = p.Version
	}
}
