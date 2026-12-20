//go:build !windows

package devicesvc

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func hostOrigin() Origin {
	return originOf(ancestors(os.Getppid()), os.Getenv("SSH_CONNECTION"), localIP)
}

func ancestors(pid int) []process {
	var all []process
	for i := 0; pid > 1 && i < 50; i++ {
		name, parent, err := lookProcess(pid)
		if err != nil {
			break
		}
		all = append(all, process{name, sshConnection(pid)})
		pid = parent
	}
	return all
}

// lookProcess returns the name and the parent of a process, from /proc on Linux, else from ps.
func lookProcess(pid int) (name string, parent int, err error) {
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// pid (name) state ppid …; the name may have spaces and brackets
		i, j := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
		if i < 0 || j < i {
			return "", 0, fmt.Errorf("/proc/%d/stat can't be read", pid)
		}
		f := strings.Fields(string(b[j+1:]))
		if len(f) < 2 {
			return "", 0, fmt.Errorf("/proc/%d/stat can't be read", pid)
		}
		parent, err = strconv.Atoi(f[1])
		return string(b[i+1 : j]), parent, err
	}
	out, err := exec.Command("/bin/ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // G204: a number
	if err != nil {
		return "", 0, err
	}
	ppid, name, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	parent, err = strconv.Atoi(ppid)
	return filepath.Base(strings.TrimSpace(name)), parent, err
}

// sshConnection is the SSH_CONNECTION of a process, where root can read it (Linux).
func sshConnection(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return ""
	}
	for _, v := range bytes.Split(b, []byte{0}) {
		if c, ok := bytes.CutPrefix(v, []byte("SSH_CONNECTION=")); ok {
			return string(c)
		}
	}
	return ""
}
