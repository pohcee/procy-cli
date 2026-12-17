// Package licenses has the notices of what others wrote and the programs contain.
package licenses

import _ "embed"

// Text is all of them. The test of this package writes it: PROCY_UPDATE=1 go test ./internal/licenses
//
//go:embed third-party.txt
var Text string
