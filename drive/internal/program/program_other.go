//go:build !linux && !windows

package program

// Drives, which need this, aren't built for other systems; their programs can't be told apart here.

func id(int) string { return "" }

func alive(string) bool { return false }
