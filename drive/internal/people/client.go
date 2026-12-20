package people

import (
	"context"
	"strings"
)

// ResolveClient is the id of the device with exactly this name.
func (l *Login) ResolveClient(ctx context.Context, name string) (string, error) {
	a, err := l.Get(ctx, "/clients?filter%5Bname%5D="+URI(name))
	if err != nil {
		return "", err
	}
	var found []struct {
		ID string `json:"id"`
	}
	if a.Data(&found) != nil {
		return "", Failf("Unexpected answer from %s for /clients.", l.Host)
	}
	if len(found) == 1 {
		return found[0].ID, nil
	}
	return "", Failf("Unable to find exact match for client: %s", name)
}

// URI writes a string for a query, as jq's @uri does: only letters, digits and -_.~ stay.
func URI(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte("0123456789ABCDEF"[c>>4])
		b.WriteByte("0123456789ABCDEF"[c&15])
	}
	return b.String()
}
