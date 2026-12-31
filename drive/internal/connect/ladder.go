package connect

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/pohcee/procy-server/share/session"

	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// Exit statuses of procy connect and forward.
const (
	ExitDone      = 0
	ExitError     = 1 // network, proxy, anything unexpected
	ExitRefused   = 2 // the server or the device refused: never try another way
	ExitOldServer = 3 // the server can't do this yet; the caller may open a port tunnel, unless end to end
	ExitNotE2E    = 4 // end to end was asked, and the connection wouldn't be encrypted to the device
)

// Error is why a connection didn't open, or ended, with the exit status that says what the caller may do.
type Error struct {
	Exit    int
	Code    string
	Message string
	// Passing marks an error of the network or of the server that another try may get past: the server is
	// restarting, a load balancer has no server for a moment, the network broke. Proxies, certificates and answers
	// that aren't Procy's aren't passing. Codes of the server say it themselves (Classify).
	Passing bool
}

func (e *Error) Error() string { return e.Message }

// Codes that procy makes itself.
const (
	CodeOldServer = "old_server"
	CodeNetwork   = "network"
)

// What procy says for the codes of the server, when the server says nothing.
var said = map[string]string{
	"unauthorized":       "The server doesn't accept your sign-in. Sign in again: procy login.",
	"forbidden":          "You may not open connections to devices in this organization.",
	"transfer_limit":     "The organization has reached its transfer limit.",
	"no_access":          "There is no such device, or you don't have access to it.",
	"restricted_tunnels": "Rules limit your tunnels in Procy.",
	"device_offline":     "The device is offline.",
	"device_paused":      "The device is paused.",
	"device_old":         "The device can't be reached encrypted to itself: its Procy client has to be updated.",
	"node_updating":      "The Procy server is being updated. Try again in a few minutes.",
	"not_allowed":        "The device doesn't allow connections to this address (tunnel_allowed).",
	"unreachable":        "The device can't reach this address.",
	"limit":              "You have too many connections open.",
	"bad_request":        "The server didn't accept the device, address or port.",
	"wrong_key":          "The device didn't prove the key that the server named; nothing was sent to it.",
	"bad_hello":          "The device was asked for another address than you gave; nothing was sent to it.",
	"signed_out":         "Your sign-in ended.",
	"access_lost":        "You don't have access to the device any more.",
	"device_gone":        "The device is gone.",
	"server_stopping":    "The Procy server is stopping.",
	"server_error":       "The Procy server couldn't check or open the connection.",
	CodeDeviceRefuses:    "The device doesn't accept this connection (its [connections] settings).",
}

// CodeDeviceRefuses is a device that refuses the connection by its [connections] settings: people's procy
// (accept_people), or connections that the server makes itself (accept_from_server) where the server can't encrypt
// to the device. It is final, as every refusal: nothing else is tried, and no port tunnel.
const CodeDeviceRefuses = "device_refuses"

// refusedPrefix starts the device's own rejection of a channel it refuses; an older server passes it on as it is.
const refusedPrefix = "procy-refused:"

// deviceSaid is what the device's own rejections mean.
var deviceSaid = map[string]string{
	"people": "The device doesn't accept connections from people's procy (its [connections] accept_people setting).",
	"server": "The device doesn't accept connections made by the Procy server (its [connections] accept_from_server setting).",
}

// What to do next, after the server's message.
var hints = map[string]string{
	"restricted_tunnels": "Use procy tunnel.",
	"node_updating":      "Try again in a few minutes.",
}

// hint adds what to do next to message, unless it says so already.
func hint(code, message string) string {
	h := hints[code]
	if h == "" || strings.Contains(message, h) {
		return message
	}
	return message + " " + h
}

// refusal is an Error for a code of the server, or of the device.
func refusal(code, message string, endToEnd bool) *Error {
	message = plain.Text(message) // the server's, or the device's
	if what, ok := strings.CutPrefix(message, refusedPrefix); ok {
		code, message = CodeDeviceRefuses, deviceSaid[strings.TrimSpace(what)]
	}
	if message == "" {
		message = said[code]
	}
	if message == "" {
		message = fmt.Sprintf("The connection was refused (%s).", plain.Text(code))
	}
	message = hint(code, message)
	exit := ExitRefused
	if endToEnd && (code == "device_old" || code == "node_updating") {
		exit = ExitNotE2E
	}
	return &Error{Exit: exit, Code: code, Message: message}
}

// endError is a connection that the server ended.
func endError(code, message string) *Error {
	e := refusal(code, message, false)
	e.Exit = ExitError
	return e
}

// Fatal tells whether an error ends every connection to the device, not only this one: the sign-in or the access
// is gone, or the device refuses. A server or a device that is away for a moment isn't fatal (Classify).
func Fatal(err *Error) bool {
	switch err.Code {
	case "unauthorized", "forbidden", "transfer_limit", "no_access", "restricted_tunnels", "signed_out",
		"access_lost", "device_paused", CodeDeviceRefuses, CodeOldServer:
		return true
	}
	return false
}

func oldServer(endToEnd bool, device string) *Error {
	if mustDirect() {
		return &Error{Exit: ExitNoDirect, Code: CodeOldServer, Message: "This Procy server can't connect through a sign-in yet, " +
			"so there is no direct connection to " + device + ". Nothing was opened."}
	}
	if endToEnd {
		return &Error{Exit: ExitNotE2E, Code: CodeOldServer, Message: "This Procy server can't connect through a sign-in yet, " +
			"so the connection can't be encrypted to " + device + ". Nothing was opened."}
	}
	return &Error{Exit: ExitOldServer, Code: CodeOldServer, Message: "This Procy server can't connect through a sign-in yet."}
}

// foreign is an answer without Procy-Connect that doesn't mean an old server: a proxy or a portal in between.
func foreign(host string, status int) *Error {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		// a load balancer without a server behind it for a moment: the server is restarting
		return &Error{Exit: ExitError, Code: CodeNetwork, Passing: true, Message: fmt.Sprintf(
			"%s answered HTTP %d %s: the Procy server isn't reachable behind it.", host, status, http.StatusText(status))}
	}
	return &Error{Exit: ExitError, Code: CodeNetwork, Message: fmt.Sprintf(
		"Something between this computer and %s answered HTTP %d %s, not the Procy server. A proxy or a network login page may be in the way.",
		host, status, http.StatusText(status))}
}

// Sentence says how the bytes of a connection travel. It is one of the sentences that may be said about this. The
// server's names are said without control characters, so that none can rewrite the line.
func Sentence(i Info) string {
	switch {
	case i.Encrypted:
		s := "Encrypted from this computer to " + plain.Text(i.ClientName) + "."
		switch {
		case i.Path == session.PathDirect:
			s += " Direct, not through the Procy server."
		case i.NoDirect == session.CodeDirectUnsupported:
			s += " Through the Procy server: the device's Procy client is too old for a direct connection."
		case i.NoDirect == session.CodeDirectRefused, i.NoDirect == session.CodeDirectBusy:
			s += " Through the Procy server: the device takes no direct connection now."
		case i.NoDirect != "":
			s += " Through the Procy server: the networks don't allow a direct connection."
		}
		return s
	case i.Plain:
		return "Not encrypted between this computer and Procy."
	}
	return "Encrypted to Procy, and from Procy to " + plain.Text(i.ClientName) + "."
}

// Connected is the first line about a connection: who reached what, and how.
func Connected(i Info) string {
	return fmt.Sprintf("Connected to %s as %s. %s", plain.Text(i.ClientName), plain.Text(i.User), Sentence(i))
}
