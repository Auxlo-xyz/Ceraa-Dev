package mtproto

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RPCError represents an RPC error returned as result to a request
// (rpc_error#2144ca19). Ported from gotd/td/tgerr.Error.
type RPCError struct {
	Code     int    // 420
	Message  string // FLOOD_WAIT_3
	Type     string // FLOOD_WAIT
	Argument int    // 3
}

// NewRPCError creates a new *RPCError from code and message, extracting
// the argument and type from the message suffix.
func NewRPCError(code int, msg string) *RPCError {
	e := &RPCError{
		Code:    code,
		Message: msg,
	}
	e.extractArgument()
	return e
}

// extractArgument extracts Type and Argument from Message.
func (e *RPCError) extractArgument() {
	if e.Message == "" {
		return
	}

	// Defaulting Type to Message.
	e.Type = e.Message

	parts := strings.Split(e.Message, "_")
	if len(parts) < 2 {
		return
	}

	var nonDigit []string
Parts:
	for _, part := range parts {
		for _, r := range part {
			if r >= '0' && r <= '9' {
				continue
			}

			// Found non-digit part, skipping.
			nonDigit = append(nonDigit, part)
			continue Parts
		}

		// Found digit-only part, using as argument.
		argument, err := strconv.Atoi(part)
		if err != nil {
			return
		}
		e.Argument = argument
	}

	e.Type = strings.Join(nonDigit, "_")
}

func (e *RPCError) Error() string {
	if e.Type != e.Message {
		return fmt.Sprintf("rpc error code %d: %s (%d)", e.Code, e.Type, e.Argument)
	}
	return fmt.Sprintf("rpc error code %d: %s", e.Code, e.Message)
}

// IsType reports whether error has type t.
func (e *RPCError) IsType(t string) bool {
	if e == nil {
		return false
	}
	return e.Type == t
}

// IsCode reports whether error Code is equal to code.
func (e *RPCError) IsCode(code int) bool {
	if e == nil {
		return false
	}
	return e.Code == code
}

// As extracts *RPCError from err if possible.
func As(err error) (*RPCError, bool) {
	var rpcErr *RPCError
	if asErr(err, &rpcErr) {
		return rpcErr, true
	}
	return nil, false
}

// asErr is a minimal errors.As for *RPCError chains.
func asErr(err error, target **RPCError) bool {
	for err != nil {
		if e, ok := err.(*RPCError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// AsFloodWait returns wait duration and true if err is the FLOOD_WAIT
// (or FLOOD_PREMIUM_WAIT) error.
func AsFloodWait(err error) (d time.Duration, ok bool) {
	rpcErr, ok := As(err)
	if !ok {
		return 0, false
	}
	switch rpcErr.Type {
	case "FLOOD_WAIT", "FLOOD_PREMIUM_WAIT":
		return time.Second * time.Duration(rpcErr.Argument), true
	default:
		return 0, false
	}
}

// FloodWait sleeps the required duration and returns true if err is a
// flood wait error, or (false, ctx error) when the context is done.
// Ported from gotd/td/tgerr.FloodWait.
func FloodWait(ctx context.Context, err error) (bool, error) {
	if d, ok := AsFloodWait(err); ok {
		timer := time.NewTimer(d + 1*time.Second)
		defer timer.Stop()

		select {
		case <-timer.C:
			return true, err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	return false, err
}

// badMessageError is returned when the server rejects a message with a
// bad_msg_notification or bad_server_salt. Ported from gotd/td/mtproto.
type badMessageError struct {
	Code    int
	NewSalt int64
}

const (
	codeMessageIDTooLow     = 16
	codeMessageIDTooHigh    = 17
	codeIncorrectServerSalt = 48
)

func (c badMessageError) Error() string {
	description := map[int]string{
		codeMessageIDTooLow:     "msg_id too low",
		codeMessageIDTooHigh:    "msg_id too high",
		codeIncorrectServerSalt: "incorrect server salt",

		18: "incorrect two lower order msg_id bits",
		19: "container msg_id is the same as msg_id of a previously received message",
		20: "message too old",
		32: "msg_seqno too low",
		33: "msg_seqno too high",
		34: "even msg_seqno expected, but odd received",
		35: "odd msg_seqno expected, but even received",
	}[c.Code]
	if description == "" {
		return fmt.Sprintf("bad msg error code %d", c.Code)
	}
	return description
}

// ProtocolErr represents a transport-level protocol error, like the
// -404 AUTH_KEY_NOT_FOUND code sent by the server in place of a message.
type ProtocolErr struct {
	Code int32
}

func (p *ProtocolErr) Error() string {
	switch p.Code {
	case -404:
		return "auth key not found"
	case -429:
		return "transport flood"
	case -444:
		return "wrong DC"
	default:
		return fmt.Sprintf("protocol error %d", p.Code)
	}
}

// errAuthKeyRotated is delivered to pending requests when the transport
// layer regenerated the auth key (server lost our key). Invoke retries once.
var errAuthKeyRotated = errorString("auth key was regenerated")

type errorString string

func (e errorString) Error() string { return string(e) }
