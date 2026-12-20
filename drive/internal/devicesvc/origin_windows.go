package devicesvc

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getSystemMetrics = windows.NewLazySystemDLL("user32.dll").NewProc("GetSystemMetrics")

const smRemoteSession = 0x1000

func hostOrigin() Origin {
	o := originOf(ancestors(), os.Getenv("SSH_CONNECTION"), localIP)
	if o == Elsewhere {
		// Remote desktop: Windows doesn't tell whether the connection comes through the client.
		if remote, _, _ := getSystemMetrics.Call(smRemoteSession); remote != 0 {
			return MaybeClient
		}
	}
	return o
}

func ancestors() []process {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(h) }()
	all := map[uint32]windows.ProcessEntry32{}
	e := windows.ProcessEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(h, &e); err == nil; err = windows.Process32Next(h, &e) {
		all[e.ProcessID] = e
	}
	var found []process
	pid := windows.GetCurrentProcessId()
	for i := 0; i < 50; i++ {
		e, ok := all[pid]
		if !ok || pid == 0 {
			break
		}
		if i > 0 {
			found = append(found, process{name: windows.UTF16ToString(e.ExeFile[:])})
		}
		pid = e.ParentProcessID
	}
	return found
}
