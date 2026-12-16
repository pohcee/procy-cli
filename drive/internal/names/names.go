// Package names shows names of files that Windows can't have, such as "a:b" or "aux.txt", in a way that it can. Each
// changed character becomes a similar one with a ‛ before it, so the name can always be changed back.
package names

import "strings"

const mark = '‛' // U+201B

var (
	similar = map[rune]rune{'\\': '＼', ':': '：', '*': '＊', '?': '？', '"': '＂', '<': '＜', '>': '＞', '|': '｜'}
	ends    = map[rune]rune{'.': '．', ' ': '␠'} // Windows drops these at the end
	back    = map[rune]rune{mark: mark}
)

func init() {
	for c := rune(1); c < ' '; c++ {
		similar[c] = '␀' + c
	}
	similar[0x7f] = '␡'
	for _, m := range []map[rune]rune{similar, ends} {
		for c, s := range m {
			back[s] = c
		}
	}
}

// reserved are devices in every folder of Windows, with any extension.
var reserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true}

func init() {
	for _, port := range []string{"COM", "LPT"} {
		for _, n := range "0123456789¹²³" {
			reserved[port+string(n)] = true
		}
	}
}

// Encode returns the name that Windows gets for one on the device.
func Encode(name string) string {
	var b strings.Builder
	last := len(name) - 1
	stem := name
	if i := strings.IndexByte(name, '.'); i >= 0 {
		stem = name[:i]
	}
	device := reserved[strings.ToUpper(strings.TrimRight(stem, " "))]
	for i, c := range name {
		if device && i == len(stem) && i != last { // a dot at the end is changed anyway
			b.WriteRune(mark)
		}
		s, ok := similar[c]
		if !ok && i == last {
			s, ok = ends[c]
		}
		switch {
		case ok:
			b.WriteRune(mark)
			b.WriteRune(s)
		case c == mark:
			b.WriteRune(mark)
			b.WriteRune(mark)
		default:
			b.WriteRune(c)
		}
	}
	if device && len(stem) == len(name) {
		b.WriteRune(mark)
	}
	return b.String()
}

// Decode returns the name on the device for one of Windows.
func Decode(name string) string {
	if !strings.ContainsRune(name, mark) {
		return name
	}
	var b strings.Builder
	r := []rune(name)
	for i := 0; i < len(r); i++ {
		if r[i] != mark {
			b.WriteRune(r[i])
			continue
		}
		if i+1 == len(r) || r[i+1] == '.' {
			continue // after the name of a device
		}
		if c, ok := back[r[i+1]]; ok {
			b.WriteRune(c)
			i++
			continue
		}
		b.WriteRune(mark)
	}
	return b.String()
}

// EncodePath and DecodePath do it for each part of a path with slashes.
func EncodePath(path string) string { return each(path, Encode) }

// DecodePath is the way back of EncodePath.
func DecodePath(path string) string { return each(path, Decode) }

func each(path string, do func(string) string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = do(p)
	}
	return strings.Join(parts, "/")
}
