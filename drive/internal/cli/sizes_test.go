package cli

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSizes(t *testing.T) {
	for in, want := range map[string]int64{"50GB": 50e9, "1.5TB": 1.5e12, "512MiB": 512 << 20, "10 gb": 10e9, "1000": 1000, "2G": 2e9} {
		n, err := parseSize(in)
		require.NoError(t, err, in)
		require.Equal(t, want, n, in)
	}
	for _, in := range []string{"", "GB", "-1GB", "5XB", "1e3"} {
		_, err := parseSize(in)
		require.Error(t, err, in)
	}
	require.Equal(t, "50 GB", formatSize(50e9))
	require.Equal(t, "1.5 TB", formatSize(1.5e12))
	require.Equal(t, "999 bytes", formatSize(999))
	require.True(t, isShared("Shared"))
	require.False(t, isShared("shared:/x"))
}
