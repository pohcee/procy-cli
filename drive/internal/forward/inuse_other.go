//go:build !windows

package forward

func isInUse(error) bool { return false }
