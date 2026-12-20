// Package plain makes texts of a server fit for a terminal.
package plain

import "strings"

// Text drops the control characters that a text of a server could hide a terminal command in (C0 and C1 controls,
// DEL, and the line separators and direction marks that change how a line reads); a newline or a tab becomes a space.
func Text(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case r < 0x20, r >= 0x7f && r < 0xa0, r == 0x2028, r == 0x2029, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}
