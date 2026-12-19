package licenses

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const intro = `procy-drive, which is procy.exe on Windows, is under the Apache License 2.0:
https://github.com/pohcee/procy-cli/blob/main/LICENSE

On Windows, drives need this driver, which is installed apart from it:

WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos
https://github.com/winfsp/winfsp

The programs contain the following works of others.
`

// Whatever is linked into a release for any system has its notices in the text.
func TestText(t *testing.T) {
	run := func(env []string, args ...string) string {
		cmd := exec.Command("go", args...) //nolint:gosec // G204: a test
		cmd.Dir = filepath.Join("..", "..")
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	modules := map[string]string{"rclone (parts of v1.76.1), https://rclone.org": filepath.Join("..", "rclone")}
	root := run(nil, "env", "GOROOT")
	if _, err := os.Stat(filepath.Join(root, "LICENSE")); err != nil {
		root = filepath.Join(root, "..", "..", "share", "go") // as some distributions have it
	}
	modules["The Go standard library and runtime, https://go.dev"] = root
	for _, target := range []string{
		"linux amd64", "linux arm64", "linux arm", "linux 386", "darwin amd64", "darwin arm64", "windows amd64", "windows arm64",
	} {
		system, arch, _ := strings.Cut(target, " ")
		out := run([]string{"CGO_ENABLED=0", "GOFLAGS=", "GOOS=" + system, "GOARCH=" + arch},
			"list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}\t{{.Dir}}{{end}}{{end}}", "./cmd/procy-drive")
		for line := range strings.Lines(out) {
			if name, dir, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
				modules[name] = dir
			}
		}
	}
	names := make([]string, 0, len(modules))
	for name := range modules {
		names = append(names, name)
	}
	slices.Sort(names)
	var want strings.Builder
	want.WriteString(intro)
	isNotice := regexp.MustCompile(`(?i)^(licen[sc]e|copying|notice|patents|authors)(\.(txt|md))?$`)
	for _, name := range names {
		want.WriteString("\n" + strings.Repeat("=", 80) + "\n" + name + "\n" + strings.Repeat("=", 80) + "\n")
		entries, err := os.ReadDir(modules[name])
		require.NoError(t, err)
		found := false
		for _, e := range entries {
			if isNotice.MatchString(e.Name()) {
				b, err := os.ReadFile(filepath.Join(modules[name], e.Name()))
				require.NoError(t, err)
				want.WriteString("\n" + strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n")) + "\n")
				found = found || regexp.MustCompile(`(?i)^(licen|copying)`).MatchString(e.Name())
			}
		}
		require.True(t, found, "%s has no license in %s", name, modules[name])
	}
	if os.Getenv("PROCY_UPDATE") != "" {
		require.NoError(t, os.WriteFile("third-party.txt", []byte(want.String()), 0o644)) //nolint:gosec // G306: for all
		return
	}
	require.Equal(t, want.String(), strings.ReplaceAll(Text, "\r\n", "\n"), "run: PROCY_UPDATE=1 go test ./internal/licenses")
}
