package auth

import (
	"os"
	"path/filepath"
)

func windowsDir() (string, bool) {
	dir := os.Getenv("APPDATA")
	return filepath.Join(dir, "Procy"), dir != ""
}
