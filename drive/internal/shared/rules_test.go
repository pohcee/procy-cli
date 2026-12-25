package shared

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The server merges a person's rules (read on everything, write on reports/): write only under reports/.
func TestRulesMergedOverlap(t *testing.T) {
	rs := Rules{{Folder: "", Write: false}, {Folder: "reports/", Write: true}}
	require.True(t, rs.Readable(""))
	require.True(t, rs.Readable("a/b.txt"))
	require.False(t, rs.Writable("a.txt"))
	require.False(t, rs.Writable("reportsX/a.txt"))
	require.True(t, rs.Writable("reports"))
	require.True(t, rs.Writable("reports/x/y.txt"))
	require.True(t, rs.AnyWrite())
}

func TestRulesLeading(t *testing.T) {
	rs := Rules{{Folder: "teams/sales/", Write: true}, {Folder: "teams/hr/", Write: false}, {Folder: "public/"}}
	require.False(t, rs.Readable(""))
	names, ok := rs.Leading("")
	require.True(t, ok)
	require.Equal(t, []string{"public", "teams"}, names)
	names, ok = rs.Leading("teams")
	require.True(t, ok)
	require.Equal(t, []string{"hr", "sales"}, names)
	_, ok = rs.Leading("other")
	require.False(t, ok)
	_, ok = rs.Leading("tea")
	require.False(t, ok)
	require.False(t, Rules{{Folder: "x/"}}.AnyWrite())
}

func TestRulesOnly(t *testing.T) {
	rs := Rules{{Folder: "teams/sales/", Write: true}, {Folder: "public/"}, {Folder: "public/x/", Write: true}}
	require.True(t, rs.Only("teams/sales"))
	require.False(t, rs.Only("teams"))
	require.False(t, rs.Only("teams/sales/a"))
	require.True(t, rs.Only("public"))
	require.False(t, rs.Only("public/x"), "public/ is around it")
	require.False(t, Rules{{Folder: ""}}.Only(""))
}
