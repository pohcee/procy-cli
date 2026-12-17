package names

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEncode(t *testing.T) {
	for name, want := range map[string]string{
		"report.docx": "report.docx", ".bashrc": ".bashrc", "Größe ☃": "Größe ☃", "a：b": "a：b",
		"a:b": "a‛：b", `a\b`: "a‛＼b", "what?": "what‛？", "end.": "end‛．", "end ": "end‛␠", "a. b": "a. b", "..x": "..x",
		"CON": "CON‛", "aux.txt": "aux‛.txt", "com1.tar.gz": "com1‛.tar.gz", "console": "console", "nul .x": "nul ‛.x",
		"‛": "‛‛", "a\tb": "a‛␉b", "con.": "con‛．",
	} {
		got := Encode(name)
		if got != want {
			t.Errorf("%q: %q, not %q", name, got, want)
		}
		if back := Decode(got); back != name {
			t.Errorf("%q: back %q", name, back)
		}
	}
	if got := EncodePath("/a:b/CON"); got != "/a‛：b/CON‛" || DecodePath(got) != "/a:b/CON" {
		t.Error(got)
	}
}

func FuzzRoundTrip(f *testing.F) {
	for _, s := range []string{"a:b", "CON", "con.", "‛.", "‛‛.", "nul.‛", "．", "‛．", "x ", "‛"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if !utf8.ValidString(name) || strings.ContainsAny(name, "/\x00") || name == "" || name == "." || name == ".." {
			t.Skip()
		}
		e := Encode(name)
		if Decode(e) != name {
			t.Fatalf("%q %q %q", name, e, Decode(e))
		}
		if strings.ContainsAny(e, `\:*?"<>|`) || strings.HasSuffix(e, ".") || strings.HasSuffix(e, " ") {
			t.Fatalf("%q: Windows can't have %q", name, e)
		}
	})
}
