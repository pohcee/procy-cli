// Package program tells the programs of this computer apart, also after the number of one that ended is used again.
package program

// ID returns what a program is known by, and "" if it can't be told. pid may be that of one of its threads.
func ID(pid int) string {
	if pid <= 0 {
		return ""
	}
	return id(pid)
}

// Alive tells whether a program still runs. The program "" doesn't.
func Alive(id string) bool { return id != "" && alive(id) }
