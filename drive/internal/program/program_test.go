package program

import (
	"os"
	"os/exec"
	"testing"
)

func TestPrograms(t *testing.T) {
	me := ID(os.Getpid())
	if me == "" || me != ID(os.Getpid()) || !Alive(me) {
		t.Fatalf("%q", me)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=none") //nolint:gosec // G204: ourselves
	cmd.Stdin, _, _ = os.Pipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	other := ID(cmd.Process.Pid)
	_ = cmd.Wait()
	if other == me || Alive(other) {
		t.Fatalf("%q after it ended", other)
	}
	if ID(0) != "" || Alive("") || Alive("1-2-3") {
		t.Fatal("somebody who can't be")
	}
}
