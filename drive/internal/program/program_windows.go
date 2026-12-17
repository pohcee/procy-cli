package program

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

func id(pid int) string {
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)) //nolint:gosec // G115: from Windows
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(p) }()
	var code uint32
	const stillActive = 259
	if windows.GetExitCodeProcess(p, &code) != nil || code != stillActive {
		return ""
	}
	var began, ended, kernel, user windows.Filetime
	if windows.GetProcessTimes(p, &began, &ended, &kernel, &user) != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", pid, began.Nanoseconds())
}

func alive(known string) bool {
	number, _, _ := strings.Cut(known, "-")
	pid, err := strconv.Atoi(number)
	return err == nil && id(pid) == known
}
