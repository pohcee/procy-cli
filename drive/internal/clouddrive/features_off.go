//go:build !((linux && (amd64 || arm64)) || windows)

// Package clouddrive is `procy storage drive`, which this program doesn't have on this system: cloud drives work on
// Linux (64-bit) and Windows.
package clouddrive

// Built tells whether this program has cloud drives.
const Built = false

// Features are none here.
func Features() []string { return []string{} }

// Why tells why there are no drives here.
func Why() string { return "cloud drives work on Linux (64-bit) and Windows" }
