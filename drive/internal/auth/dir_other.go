//go:build !windows

package auth

func windowsDir() (string, bool) { return "", false }
