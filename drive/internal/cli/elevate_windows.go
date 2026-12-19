package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// shellExecuteInfo is SHELLEXECUTEINFOW.
type shellExecuteInfo struct {
	size        uint32
	mask        uint32
	hwnd        windows.Handle
	verb        *uint16
	file        *uint16
	parameters  *uint16
	directory   *uint16
	show        int32
	instApp     windows.Handle
	idList      uintptr
	class       *uint16
	keyClass    windows.Handle
	hotKey      uint32
	iconMonitor windows.Handle
	process     windows.Handle
}

const seeMaskNoCloseProcess = 0x00000040

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// elevateWindows runs procy as administrator: Windows asks the person (UAC). The elevated program writes into a
// file of this person, which is shown afterwards, because it can't write to this terminal.
var elevateWindows = func(ctx context.Context, exe string, args []string, out *bytes.Buffer) (int, error) {
	f, err := os.CreateTemp("", "procy-service-*.txt")
	if err != nil {
		return 0, err
	}
	name := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(name) }()
	args = append(append([]string(nil), args...), "--output", name)
	quoted := make([]string, len(args))
	for i, x := range args {
		quoted[i] = syscall.EscapeArg(x)
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	params, _ := windows.UTF16PtrFromString(strings.Join(quoted, " "))
	info := shellExecuteInfo{mask: seeMaskNoCloseProcess, verb: verb, file: file, parameters: params, show: windows.SW_HIDE}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return 0, errors.New("elevation was refused; run this in a terminal opened as administrator")
		}
		return 0, fmt.Errorf("running procy as administrator: %w", err)
	}
	defer func() { _ = windows.CloseHandle(info.process) }()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = windows.TerminateProcess(info.process, 130)
		case <-done:
		}
	}()
	_, err = windows.WaitForSingleObject(info.process, windows.INFINITE)
	close(done)
	if err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.process, &code); err != nil {
		return 0, err
	}
	b, _ := os.ReadFile(name)
	out.Write(b)
	return int(code), nil
}
