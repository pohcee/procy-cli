package devicesvc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A file that a person can write (any file in a person's temporary folder) isn't used by procy service update.
func TestProcyJSONWindowsACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "procy.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"v":1,"pairing_url":"https://procy.example/pairing"}`), 0o600))
	s := Host
	_, err := s.ReadProcyJSON(path, true)
	require.ErrorContains(t, err, "not used")
	_, err = s.ReadProcyJSON(path, false)
	require.NoError(t, err)
}
