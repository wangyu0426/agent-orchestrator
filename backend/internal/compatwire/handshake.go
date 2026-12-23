package compatwire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// maxHandshake bounds a handshake even when the caller's context does not.
const maxHandshake = 5 * time.Second

// Conn is the part of a local, already authenticated connection a handshake
// needs. Every net.Conn satisfies it.
type Conn interface {
	io.ReadWriter
	SetDeadline(time.Time) error
}

type rejection struct {
	HelloVersion int     `json:"hello_version"`
	Outcome      Outcome `json:"outcome"`
	Code         Code    `json:"code"`
}

// Initiate sends local first and negotiates with the peer's answer. On error
// the caller must close conn, and no request may have been sent on it.
func Initiate(ctx context.Context, conn Conn, local Hello, authenticatedPeer Role) (*Session, error) {
	return withDeadline(ctx, conn, func() (*Session, error) {
		if err := writeHello(conn, local); err != nil {
			return nil, err
		}
		remote, err := readHello(conn)
		if err != nil {
			return nil, err
		}
		return Negotiate(local, remote, authenticatedPeer)
	})
}

// Respond waits for the peer's hello, then answers with local or with a
// rejection. On error the caller must close conn.
func Respond(ctx context.Context, conn Conn, local Hello, authenticatedPeer Role) (*Session, error) {
	return withDeadline(ctx, conn, func() (*Session, error) {
		session, err := func() (*Session, error) {
			remote, err := readHello(conn)
			if err != nil {
				return nil, err
			}
			return Negotiate(local, remote, authenticatedPeer)
		}()
		if err != nil {
			var protocolErr *Error
			if errors.As(err, &protocolErr) {
				writeRejection(conn, protocolErr)
			}
			return nil, err
		}
		if err := writeHello(conn, local); err != nil {
			return nil, err
		}
		return session, nil
	})
}

func withDeadline(ctx context.Context, conn Conn, exchange func() (*Session, error)) (*Session, error) {
	ctx, cancel := context.WithTimeout(ctx, maxHandshake)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("local wire: set handshake deadline: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	session, err := exchange()
	if !stop() {
		// The deadline callback ran or is running, so conn is unusable even if
		// the exchange finished first.
		return nil, fmt.Errorf("local wire: handshake: %w", errors.Join(ctx.Err(), err))
	}
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("local wire: clear handshake deadline: %w", err)
	}
	return session, nil
}

func writeHello(conn Conn, hello Hello) error {
	payload, err := EncodeHello(hello)
	if err != nil {
		return err
	}
	return writeFrame(conn, Frame{Type: FrameHello, Payload: payload})
}

func writeFrame(conn Conn, frame Frame) error {
	wire, err := EncodeFrame(frame)
	if err != nil {
		return err
	}
	if _, err := conn.Write(wire); err != nil {
		return fmt.Errorf("local wire: write frame: %w", err)
	}
	return nil
}

// writeRejection is best effort: the local error is what matters.
func writeRejection(conn Conn, reason *Error) {
	payload, err := encodeControl(rejection{HelloVersion: HelloVersion, Outcome: reason.Outcome, Code: reason.Code})
	if err == nil {
		_ = writeFrame(conn, Frame{Type: FrameReject, Payload: payload})
	}
}

func readHello(conn Conn) (Hello, error) {
	frame, err := ReadFrame(conn)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return Hello{}, reject(CodeTruncatedFrame, "peer closed before its hello")
		}
		return Hello{}, err
	}
	switch frame.Type {
	case FrameHello:
		return DecodeHello(frame.Payload)
	case FrameReject:
		return Hello{}, decodeRejection(frame.Payload)
	default:
		return Hello{}, reject(CodeUnexpectedFrame, "type 0x%02x before hello", byte(frame.Type))
	}
}

func decodeRejection(payload []byte) error {
	var r rejection
	if err := decodeControl(payload, false, &r); err != nil {
		return err
	}
	if !validName(string(r.Code)) {
		return reject(CodeMalformed, "invalid rejection code")
	}
	if r.Outcome != OutcomeIncompatible && r.Outcome != OutcomeDenied {
		r.Outcome = OutcomeUnknown
	}
	return &Error{Outcome: r.Outcome, Code: r.Code, Detail: "rejected by peer"}
}
