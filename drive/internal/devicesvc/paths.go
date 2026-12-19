package devicesvc

import "strings"

// Paths are the device client's files. Stage is "" where there is no supervised updater.
type Paths struct {
	Client, Config, Stage, ProcyJSON string
	goos                             string
}

const winDir = `C:\Program Files\rport`

// Default is Host.Paths().
func Default() Paths { return Host.Paths() }

// Paths are the files of this system: the client the service runs is /usr/bin/rport (packages) before
// /usr/local/bin/rport, as current_binary of the update script.
func (s System) Paths() Paths {
	switch s.GOOS {
	case "windows":
		return Paths{Client: winDir + `\rport.exe`, Config: winDir + `\rport.conf`, Stage: winDir + `\update`,
			ProcyJSON: winDir + `\procy.json`, goos: s.GOOS}
	case "linux":
		client := "/usr/local/bin/rport"
		if s.Exists("/usr/bin/rport") {
			client = "/usr/bin/rport"
		}
		return Paths{Client: client, Config: "/etc/rport/rport.conf", Stage: "/var/lib/rport-update",
			ProcyJSON: "/etc/rport/procy.json", goos: s.GOOS}
	}
	return Paths{Client: "/usr/local/bin/rport", Config: "/etc/rport/rport.conf", ProcyJSON: "/etc/rport/procy.json", goos: s.GOOS}
}

// WithConfig uses another rport.conf; procy.json is beside it, and on Windows the client and the update result too.
func (p Paths) WithConfig(path string) Paths {
	if path == "" {
		return p
	}
	sep := "/"
	if p.goos == "windows" {
		sep = `\`
	}
	dir := "."
	if i := strings.LastIndexAny(path, sep+"/"); i >= 0 {
		dir = path[:i]
	}
	p.Config = path
	p.ProcyJSON = dir + sep + "procy.json"
	if p.goos == "windows" {
		p.Client = dir + sep + "rport.exe"
		p.Stage = dir + sep + "update"
	}
	return p
}
