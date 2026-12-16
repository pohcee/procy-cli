//go:build !windows

package cache

import "os"

func makeSparse(*os.File) {}
