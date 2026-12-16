package address

import "testing"

func TestParse(t *testing.T) {
	for in, want := range map[string]Source{
		"web-01:":                             {"web-01", "sftp", "", 0, "", ""},
		"web-01:/var/www":                     {"web-01", "sftp", "", 0, "", "/var/www"},
		"web-01:/var/www//":                   {"web-01", "sftp", "", 0, "", "/var/www"},
		"web-01:/":                            {"web-01", "sftp", "", 0, "", "/"},
		"-rf:/var/www":                        {"-rf", "sftp", "", 0, "", "/var/www"},
		"c1:/var/www":                         {"c1", "sftp", "", 0, "", "/var/www"},
		`my pc:/srv/it's $5 & 10%`:            {"my pc", "sftp", "", 0, "", `/srv/it's $5 & 10%`},
		`my pc:/odd name\/`:                   {"my pc", "sftp", "", 0, "", `/odd name\`},
		"pc:/C:/Data":                         {"pc", "sftp", "", 0, "", "/C:/Data"},
		`win-dc1:C:\Data`:                     {"win-dc1", "smb", "", 0, "C$", "Data"},
		"my pc:C:/":                           {"my pc", "smb", "", 0, "C$", ""},
		"pc:d:":                               {"pc", "smb", "", 0, "D$", ""},
		`my pc:C:\Program Files (x86)\A & B`:  {"my pc", "smb", "", 0, "C$", "Program Files (x86)/A & B"},
		"web-01://nas/projects":               {"web-01", "smb", "nas", 0, "projects", ""},
		"web-01://localhost/data":             {"web-01", "smb", "", 0, "data", ""},
		"web-01://[fe80::1]:1445/projects":    {"web-01", "smb", "fe80::1", 1445, "projects", ""},
		"web-01://nas:445/projects/a/b/":      {"web-01", "smb", "nas", 0, "projects", "a/b"},
		`web-01:\\nas\100% C$\sub`:            {"web-01", "smb", "nas", 0, "100% C$", "sub"},
		"web-01://nas/100% C$":                {"web-01", "smb", "nas", 0, "100% C$", ""},
		"web-01://127.0.0.1:1445/C$/Users/me": {"web-01", "smb", "", 1445, "C$", "Users/me"},
	} {
		got, err := Parse(in)
		if err != nil || *got != want {
			t.Errorf("%s: %+v %v", in, got, err)
			continue
		}
		if again, err := Parse(got.String()); err != nil || *again != want {
			t.Errorf("%s: written as %s", in, got)
		}
	}
	for _, in := range []string{
		"", "web-01", ":/x", "web-01:www", "web-01://nas", "web-01:///x", "web-01://nas:0/x", "web-01://nas:x/y", "web-01://fe80::1/x",
		"web-01://nas/a/../b", "web-01://nas/a:b", `pc:C:\..\x`, "web-01:/a\nb", "web-01://[x]/y", "web-01://[::1/y", `pc:C:\a?`,
	} {
		if got, err := Parse(in); err == nil {
			t.Errorf("%q: %+v", in, got)
		}
	}
}
