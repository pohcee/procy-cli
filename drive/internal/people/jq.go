package people

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Object is a JSON object that keeps the order of its keys, as jq does.
type Object struct {
	keys   []string
	values map[string]any
}

// Get returns a value, nil if there is none.
func (o *Object) Get(key string) any { return o.values[key] }

// Has tells whether there is a value, also null.
func (o *Object) Has(key string) bool {
	_, ok := o.values[key]
	return ok
}

// Set sets a value: a new key comes last.
func (o *Object) Set(key string, v any) {
	if o.values == nil {
		o.values = map[string]any{}
	}
	if !o.Has(key) {
		o.keys = append(o.keys, key)
	}
	o.values[key] = v
}

// Add sets all values of another one, as jq's + does.
func (o *Object) Add(other *Object) {
	for _, k := range other.keys {
		o.Set(k, other.values[k])
	}
}

// ParseJSON reads one JSON value: nil, bool, json.Number, string, []any or *Object.
func ParseJSON(b []byte) (any, error) {
	if !json.Valid(b) { // also too deep, or more than one value
		return nil, errors.New("not JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return parseValue(d)
}

func parseValue(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('['):
		list := []any{}
		for d.More() {
			v, err := parseValue(d)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err = d.Token()
		return list, err
	case json.Delim('{'):
		o := &Object{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			v, err := parseValue(d)
			if err != nil {
				return nil, err
			}
			o.Set(key.(string), v) //nolint:errcheck // a key is a string
		}
		_, err = d.Token()
		return o, err
	}
	return t, nil
}

// Truthy is what jq takes for true: all but null and false.
func Truthy(v any) bool { return v != nil && v != false }

// Field returns the first of the names in an object that has a truthy value, as jq's .a // .b; nil if v is no object.
func Field(v any, names ...string) any {
	o, ok := v.(*Object)
	if !ok {
		return nil
	}
	for _, name := range names {
		if x := o.Get(name); Truthy(x) {
			return x
		}
	}
	return nil
}

// Raw is a value as jq -r prints it: a string as it is, anything else as JSON.
func Raw(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return JSON(v)
}

// Str is Raw of a truthy value, else "": jq -r '... // empty'.
func Str(v any) string {
	if !Truthy(v) {
		return ""
	}
	return Raw(v)
}

// JSON writes a value as jq does: indented, with the letters themselves where Go writes <.
func JSON(v any) string { return string(appendJSON(nil, v, "\n")) }

func appendJSON(b []byte, v any, line string) []byte {
	switch v := v.(type) {
	case string:
		return appendString(b, v)
	case []any:
		if len(v) == 0 {
			return append(b, "[]"...)
		}
		for i, x := range v {
			b = append(append(b, "[,"[min(i, 1)]), line+"  "...)
			b = appendJSON(b, x, line+"  ")
		}
		return append(append(b, line...), ']')
	case *Object:
		if len(v.keys) == 0 {
			return append(b, "{}"...)
		}
		for i, k := range v.keys {
			b = append(append(b, "{,"[min(i, 1)]), line+"  "...)
			b = append(appendString(b, k), ": "...)
			b = appendJSON(b, v.values[k], line+"  ")
		}
		return append(append(b, line...), '}')
	}
	x, _ := json.Marshal(v) // null, a bool or a number
	return append(b, x...)
}

func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b = append(b, '\\', byte(r))
		case r == '\b':
			b = append(b, `\b`...)
		case r == '\f':
			b = append(b, `\f`...)
		case r == '\n':
			b = append(b, `\n`...)
		case r == '\r':
			b = append(b, `\r`...)
		case r == '\t':
			b = append(b, `\t`...)
		case r < 0x20 || r == 0x7f:
			b = fmt.Appendf(b, `\u%04x`, r)
		default:
			b = utf8.AppendRune(b, r)
		}
	}
	return append(b, '"')
}

// TSV is a cell as jq's @tsv writes it.
func TSV(v any) string {
	if v == nil {
		return ""
	}
	return strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`).Replace(Raw(v))
}

// Printable drops what a text of a server could hide a terminal command in: control characters (the Bash commands
// dropped those of ASCII), and the line separators and direction marks that change how a line reads.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20, r >= 0x7f && r < 0xa0, r == 0x2028, r == 0x2029, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "\ufffd"))
}

var digits = regexp.MustCompile(`^[0-9]{1,15}$`)

// Uint is a text as a number from least to most, or def if it isn't a plain decimal one.
func Uint(s string, def, least, most int64) int64 {
	if digits.MatchString(s) {
		def, _ = strconv.ParseInt(s, 10, 64)
	}
	return min(max(def, least), most)
}
