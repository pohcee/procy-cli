package plain_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pohcee/procy-cli/drive/internal/plain"
)

func TestText(t *testing.T) {
	require.Equal(t, "erp-gateway", plain.Text("erp-gateway"))
	require.Equal(t, "a[2Kb c d", plain.Text("a\r\x1b[2Kb\nc\td\x07"))
	require.Equal(t, "ab", plain.Text("a\u009b\u202eb\u2066\x7f"))
	require.Equal(t, "Zürich ✓", plain.Text("Zürich ✓"))
}
