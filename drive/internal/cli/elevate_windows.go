package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/pohcee/procy-cli/drive/internal/devicesvc"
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

// The output of the elevated procy can't go to this terminal. The elevated procy makes a folder that only
// administrators can write and this person can read, and this procy shows what it writes there. Its name is random,
// so that nobody can make it before; the elevated procy refuses a folder that exists.
const outputPrefix, outputFile = "procy-output-", "output.txt"

var outputSpec = regexp.MustCompile(`^([A-Z2-7]{26}):(S-1-[0-9-]+)$`)

func openElevatedOutput(spec string) (io.WriteCloser, error) {
	m := outputSpec.FindStringSubmatch(spec)
	if m == nil {
		return nil, errUsage
	}
	dir, err := devicesvc.AdminDir(outputPrefix+m[1], m[2])
	if err != nil {
		return nil, err
	}
	name := filepath.Join(dir, outputFile)
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	devicesvc.RemoveAtRestart(name, dir) // this person can't delete it
	return f, nil
}

// elevateWindows runs procy as administrator: Windows asks the person (UAC). Its output goes to out while it runs.
var elevateWindows = func(ctx context.Context, exe string, args []string, out io.Writer) (int, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	token := rand.Text()
	dir, err := devicesvc.AdminDirPath(outputPrefix + token)
	if err != nil {
		return 0, err
	}
	args = elevatedArgs(args, token+":"+user.User.Sid.String())
	quoted := make([]string, len(args))
	for i, x := range args {
		quoted[i] = syscall.EscapeArg(x)
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	params, err := windows.UTF16PtrFromString(strings.Join(quoted, " "))
	if err != nil {
		return 0, err
	}
	info := shellExecuteInfo{mask: seeMaskNoCloseProcess, verb: verb, file: file, parameters: params, show: windows.SW_HIDE}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return 0, errors.New("elevation was refused; run this in a terminal opened as administrator")
		}
		return 0, fmt.Errorf("running procy as administrator: %w", err)
	}
	defer func() { _ = windows.CloseHandle(info.process) }()
	show := &shower{file: filepath.Join(dir, outputFile), out: out}
	for {
		event, err := windows.WaitForSingleObject(info.process, 100)
		if err != nil {
			return 0, err
		}
		show.more()
		if event == windows.WAIT_OBJECT_0 {
			break
		}
		if ctx.Err() != nil {
			// Windows may not let this procy end an elevated one; what that has begun, it finishes.
			_ = windows.TerminateProcess(info.process, 130)
			return 130, nil
		}
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.process, &code); err != nil {
		return 0, err
	}
	if code != 0 && show.offset == 0 {
		return 0, fmt.Errorf("procy ended with %d as administrator, and said nothing", code)
	}
	return int(code), nil
}
