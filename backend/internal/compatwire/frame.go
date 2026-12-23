package compatwire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// FrameType identifies the message in a frame.
type FrameType byte

// Frame types. The layout is the PTY host's [type][u32 big-endian length]
// [payload], and the values are ones no legacy PTY host uses, so such a host
// skips the frame. They cannot begin JSON text either, so a legacy Chat host
// fails its hello decode immediately.
const (
	FrameHello   FrameType = 0xA1
	FrameReject  FrameType = 0xA2
	FrameRequest FrameType = 0xA3
	FrameReply   FrameType = 0xA4
)

const frameHeaderSize = 5

// Per-frame payload limits. A receiver checks them before it allocates.
const (
	MaxHelloPayload   = 64 << 10
	MaxRejectPayload  = 4 << 10
	MaxRequestPayload = 512 << 10
	MaxReplyPayload   = 16 << 10
)

func (t FrameType) limit() (uint32, bool) {
	switch t {
	case FrameHello:
		return MaxHelloPayload, true
	case FrameReject:
		return MaxRejectPayload, true
	case FrameRequest:
		return MaxRequestPayload, true
	case FrameReply:
		return MaxReplyPayload, true
	default:
		return 0, false
	}
}

// Frame is one complete message.
type Frame struct {
	Type    FrameType
	Payload []byte
}

// EncodeFrame returns the wire bytes of one frame.
func EncodeFrame(frame Frame) ([]byte, error) {
	limit, known := frame.Type.limit()
	if !known {
		return nil, reject(CodeUnknownFrame, "type 0x%02x", byte(frame.Type))
	}
	if uint64(len(frame.Payload)) > uint64(limit) {
		return nil, reject(CodeOversizedFrame, "%d bytes, limit %d", len(frame.Payload), limit)
	}
	out := make([]byte, frameHeaderSize, frameHeaderSize+len(frame.Payload))
	out[0] = byte(frame.Type)
	binary.BigEndian.PutUint32(out[1:], uint32(len(frame.Payload))) //nolint:gosec // bounded by limit above
	return append(out, frame.Payload...), nil
}

// ReadFrame reads exactly one frame and never reads past it. It returns io.EOF
// only when r ends on a frame boundary. The caller bounds the wait by setting a
// read deadline on the underlying connection. After any error the stream
// position is undefined and the connection must be closed.
func ReadFrame(r io.Reader) (Frame, error) {
	var header [frameHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return Frame{}, io.EOF
		}
		return Frame{}, readError(err, "header")
	}
	frameType := FrameType(header[0])
	limit, known := frameType.limit()
	if !known {
		return Frame{}, reject(CodeUnknownFrame, "type 0x%02x", header[0])
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > limit {
		return Frame{}, reject(CodeOversizedFrame, "%d bytes, limit %d", size, limit)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return Frame{}, readError(err, "payload")
	}
	return Frame{Type: frameType, Payload: payload}, nil
}

func readError(err error, part string) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return reject(CodeTruncatedFrame, "stream ended inside frame %s", part)
	}
	return fmt.Errorf("local wire: read frame %s: %w", part, err)
}

// IsFrame reports whether the next byte starts a frame of this protocol. It
// consumes nothing, so on false the same reader can go to a legacy decoder.
func IsFrame(r *bufio.Reader) (bool, error) {
	first, err := r.Peek(1)
	if err != nil {
		return false, err
	}
	_, known := FrameType(first[0]).limit()
	return known, nil
}
