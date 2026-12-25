package connect

import (
	"context"
	"errors"
	"io"
	"net"
)

// Kind is how a connection ended, or why it didn't open. This is the one place that says it: the waiting of
// again, forward, and the commands that run ssh, scp and rsync all go by it.
type Kind int

const (
	// Closed: it ended as it should: one of the two ends closed it, or Ctrl+C.
	Closed Kind = iota
	// Final: it may not go on and another try won't help: a refusal, the sign-in or the access is gone, the device's
	// settings refuse it, end to end can't be had, or an error that procy can't tell.
	Final
	// Passing: the server or the device is away for a moment (a restart, an update, a device that reconnects, the
	// network): another try may get through.
	Passing
)

func (k Kind) String() string {
	switch k {
	case Closed:
		return "closed"
	case Passing:
		return "passing"
	}
	return "final"
}

// passingCodes are the codes of the server that say it, or the device, is away for a moment.
var passingCodes = map[string]bool{
	"device_offline":  true, // not connected now: it may be reconnecting (see Recent)
	"device_gone":     true, // its connection broke under an open connection: a restart of it or of the server
	"server_stopping": true, // the server restarts
	"node_updating":   true, // a rolling update: the node with the device can't open sessions yet
	"server_error":    true, // the server couldn't check or open it: its database may be restarting
}

// Classify says what an error of opening a connection, or the end of one, means.
func Classify(err error) Kind {
	var e *Error
	switch {
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, context.Canceled), errors.Is(err, net.ErrClosed):
		return Closed
	case errors.As(err, &e):
		if e.Passing || passingCodes[e.Code] {
			return Passing
		}
		return Final
	}
	return Final
}

// End is how a stream ended. The server's end frame says it; else the websocket does: its end (io.EOF, the device's
// end) or a close by this computer is Closed, and a websocket that broke or fell silent is Passing.
func (s *Stream) End() (Kind, *Error) {
	if s.keep != nil {
		return s.keep.end()
	}
	if e := s.Ended(); e != nil {
		return Classify(e), e
	}
	why := s.ws.readErr()
	if why == nil || errors.Is(why, io.EOF) || errors.Is(why, net.ErrClosed) {
		return Closed, nil
	}
	return Passing, &Error{Exit: ExitError, Code: CodeNetwork, Passing: true,
		Message: "The connection to " + s.Info.ClientName + " broke (" + why.Error() + ")."}
}
