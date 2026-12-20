package people

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The same against the Bash commands: TestParity... in internal/cli. These also run where there is no Bash.
func TestJSONLikeJQ(t *testing.T) {
	v, err := ParseJSON([]byte(`{"b":1.50,"a":[],"o":{},"s":"\u0026<ü>\u001b\n","l":[1,[null,{"x":true}]],"b":2}`))
	require.NoError(t, err)
	require.Equal(t, "{\n  \"b\": 2,\n  \"a\": [],\n  \"o\": {},\n  \"s\": \"&<ü>\\u001b\\n\",\n  \"l\": [\n    1,\n    [\n      null,\n"+
		"      {\n        \"x\": true\n      }\n    ]\n  ]\n}", JSON(v))
	for _, bad := range []string{"", "{", "{} {}", "<html>", `{"a":}`} {
		_, err := ParseJSON([]byte(bad))
		require.Error(t, err, bad)
	}
}

func TestErrorText(t *testing.T) {
	for body, want := range map[string]string{
		`{"errors":[{"code":"C","title":"T\n\u001b[1m","detail":"D"}]}`: "T[1m", `{"errors":[{"title":null,"detail":"D"}]}`: "D",
		`{"errors":[{"code":"C"}]}`: "C", `{"error":{"text":"old"}}`: "old", `{"error":"plain"}`: "plain", `{"message":"x"}`: `{  "message": "x"}`,
		"<html>\r\n<p>\tno</p>\n</html>": "<html><p>no</p></html>", "": "", "a\xffb\u009b\u202e": "a\ufffdb",
	} {
		require.Equal(t, want, (&Answer{Status: 500, Body: []byte(body)}).ErrorText(), body)
	}
	require.Equal(t, "slow_down", (&Answer{Body: []byte(`{"errors":[{"code":"slow_down"}]}`)}).ErrorCode())
	require.Equal(t, "", (&Answer{Body: []byte("<html>")}).ErrorCode())
}

func TestUint(t *testing.T) {
	for in, want := range map[string]int64{"": 5, "x": 5, "-3": 5, "+3": 5, "1e1": 5, "0": 1, "08": 8, "99": 60, "1234567890123456": 5} {
		require.Equal(t, want, Uint(in, 5, 1, 60), in)
	}
}
