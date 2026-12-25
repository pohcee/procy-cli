// Package shared is the organization's shared storage as a drive of this computer (procy mount shared): a Google
// Cloud Storage bucket, or a folder of it, that the Procy server gives short-lived access to. The files go straight
// between this computer and Google; the server only says, with each token, which folders the person may read or
// change.
package shared

import (
	"slices"
	"strings"
)

// Rule is a folder of shared storage that the person may read, or also change: what the server's token answer says.
// Folder is "" (all of it) or ends with "/", and is below the shared storage's root.
type Rule struct {
	Folder string `json:"folder"`
	Write  bool   `json:"write"`
}

// Rules are a person's merged rules.
type Rules []Rule

// in tells whether a path of the drive ("" is its root; "a/b" without slashes at the ends) is in a folder.
func in(path, folder string) bool {
	return folder == "" || strings.HasPrefix(path+"/", folder)
}

// Readable tells whether a rule lets the person see path and what is in it.
func (rs Rules) Readable(path string) bool {
	return slices.ContainsFunc(rs, func(r Rule) bool { return in(path, r.Folder) })
}

// Only tells whether path is the folder of a rule, and no rule is for a folder around it: the person's token reaches
// what is in it ("path/..."), but not the folder's own name in the bucket, so the folder is there for them whether the
// bucket has anything in it or not.
func (rs Rules) Only(path string) bool {
	if path == "" {
		return false
	}
	exact := false
	for _, r := range rs {
		switch {
		case r.Folder == path+"/":
			exact = true
		case in(path, r.Folder):
			return false
		}
	}
	return exact
}

// Writable tells whether a rule lets the person change path.
func (rs Rules) Writable(path string) bool {
	return slices.ContainsFunc(rs, func(r Rule) bool { return r.Write && in(path, r.Folder) })
}

// AnyWrite tells whether the person may change anything.
func (rs Rules) AnyWrite() bool {
	return slices.ContainsFunc(rs, func(r Rule) bool { return r.Write })
}

// Leading returns the folders in path that lead to folders of rules, when path itself isn't readable: the person
// sees them, and nothing else there. ok is false when no rule is below path.
func (rs Rules) Leading(path string) (names []string, ok bool) {
	prefix := ""
	if path != "" {
		prefix = path + "/"
	}
	for _, r := range rs {
		rest, found := strings.CutPrefix(r.Folder, prefix)
		if !found || rest == "" {
			continue
		}
		name, _, _ := strings.Cut(rest, "/")
		ok = true
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, ok
}
