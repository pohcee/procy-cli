//go:build !windows

package netcfg

// readSystem: only Windows has proxy settings that procy reads besides the environment.
func readSystem() systemProxy { return systemProxy{} }
