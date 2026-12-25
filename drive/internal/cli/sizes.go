package cli

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// isShared tells whether what a person typed as the source of a drive is the organization's shared storage. A
// device's folder has a colon (DEVICE:FOLDER), so a device named "shared" is still reached as shared:/path.
func isShared(typed string) bool { return strings.EqualFold(typed, "shared") }

// sizeUnits are those of parseSize: KB, MB, GB and TB are powers of 1000, as the website shows sizes; KiB to TiB of
// 1024.
var sizeUnits = map[string]float64{
	"": 1, "B": 1,
	"KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
	"K": 1e3, "M": 1e6, "G": 1e9, "T": 1e12,
	"KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "TIB": 1 << 40,
}

// parseSize reads a size such as 50GB, 1.5TB or 512MiB, in bytes.
func parseSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	i := strings.IndexFunc(t, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i < 0 {
		i = len(t)
	}
	unit, ok := sizeUnits[strings.ToUpper(strings.TrimSpace(t[i:]))]
	n, err := strconv.ParseFloat(t[:i], 64)
	if !ok || err != nil || n < 0 || math.IsInf(n*unit, 0) || n*unit >= math.MaxInt64 {
		return 0, fmt.Errorf("%q isn't a size, such as 50GB", s)
	}
	return int64(n * unit), nil
}

// formatSize writes bytes as the website does: 10 GB, 1.5 TB.
func formatSize(n int64) string {
	if n < 0 {
		return "-"
	}
	units := []string{"bytes", "KB", "MB", "GB", "TB", "PB"}
	x, i := float64(n), 0
	for x >= 1000 && i < len(units)-1 {
		x /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d bytes", n)
	}
	text := strconv.FormatFloat(x, 'f', 1, 64)
	return strings.TrimSuffix(text, ".0") + " " + units[i]
}
