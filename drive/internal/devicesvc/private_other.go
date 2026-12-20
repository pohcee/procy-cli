//go:build !windows

package devicesvc

import "errors"

func newAdminDir(string, string) (string, error) { return "", errors.New("only on Windows") }

// SystemProgram is the path of a program of Windows.
func SystemProgram(name string) string { return name }

func scriptEnv() []string { return nil }

// RemoveAtRestart is for Windows.
func RemoveAtRestart(...string) {}
