package vicemon

import (
	"errors"
	"fmt"
)

var (
	// ErrNotConnected is returned when a command is issued before Connect.
	ErrNotConnected = errors.New("vicemon: not connected")
	// ErrAlreadyConnected is returned by Connect when a connection is open.
	ErrAlreadyConnected = errors.New("vicemon: already connected")
	// ErrClosed is returned for operations interrupted by Close, and by
	// Subscription.Next once the subscription has been closed.
	ErrClosed = errors.New("vicemon: closed")
	// ErrProtocol is wrapped by errors caused by a malformed message.
	ErrProtocol = errors.New("vicemon: protocol error")
)

// ErrorCode is an error code reported by VICE. Codes can be matched with
// errors.Is:
//
//	if errors.Is(err, vicemon.ErrNotFound) { ... }
type ErrorCode uint8

// Error codes defined by the binary monitor protocol.
const (
	ErrNotFound         ErrorCode = 0x01 // The object does not exist.
	ErrInvalidMemspace  ErrorCode = 0x02 // The memspace is invalid.
	ErrInvalidLength    ErrorCode = 0x80 // The command length is incorrect.
	ErrInvalidParameter ErrorCode = 0x81 // A parameter value is invalid.
	ErrInvalidVersion   ErrorCode = 0x82 // The API version is not supported.
	ErrInvalidCommand   ErrorCode = 0x83 // The command type is not supported.
	ErrFailed           ErrorCode = 0x8f // The command was valid, but failed.
)

func (c ErrorCode) Error() string {
	switch c {
	case ErrNotFound:
		return "object does not exist"
	case ErrInvalidMemspace:
		return "invalid memspace"
	case ErrInvalidLength:
		return "incorrect command length"
	case ErrInvalidParameter:
		return "invalid parameter value"
	case ErrInvalidVersion:
		return "unsupported API version"
	case ErrInvalidCommand:
		return "unknown command type"
	case ErrFailed:
		return "general failure"
	}
	return fmt.Sprintf("error code 0x%02x", uint8(c))
}

// CommandError is returned when VICE rejects a command.
type CommandError struct {
	Command string    // Name of the rejected command, such as "memory get".
	Code    ErrorCode // Reason reported by VICE.
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("vicemon: %s: %s", e.Command, e.Code.Error())
}

// Unwrap returns the ErrorCode, so that errors.Is can match it.
func (e *CommandError) Unwrap() error { return e.Code }
