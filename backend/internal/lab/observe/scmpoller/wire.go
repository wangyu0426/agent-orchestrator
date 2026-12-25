package scmpoller

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// MaxFrame bounds one request or response. A frame larger than this is
// rejected before it is read, so a peer cannot make either side allocate.
const MaxFrame = 8 << 20

// Errors surfaced by the transport. Provider outcomes travel in the result
// envelope and are not among them.
var (
	ErrTransport   = errors.New("scmpoller: transport failure")
	ErrMalformed   = errors.New("scmpoller: malformed message")
	ErrInvalidPeer = errors.New("scmpoller: invalid peer")
	ErrQueueFull   = errors.New("scmpoller: job queue full")
	ErrRevoked     = errors.New("scmpoller: source generation revoked")
	ErrRemote      = errors.New("scmpoller: poller rejected job")
)

type request struct {
	Job scmjobs.Job `json:"job"`
}

type response struct {
	Result *wireResult `json:"result,omitempty"`
	// Reject is set instead of Result when the poller refused the job.
	Reject     string `json:"reject,omitempty"`
	RejectCode string `json:"rejectCode,omitempty"`
}

// wireErr is the wire form of a provider error: a class and message, plus the
// structured retry hints the observer reads from a rate-limit error.
type wireErr struct {
	Code         string    `json:"code"`
	Message      string    `json:"message"`
	RetryAfterNS int64     `json:"retryAfterNs,omitempty"`
	ResetAt      time.Time `json:"resetAt,omitempty"`
}

type wireObs struct {
	ports.SCMObservation
	Error *wireErr `json:"Error,omitempty"` // shadows the interface-typed field
}

type wireResult struct {
	scmjobs.Result
	Err          *wireErr  `json:"Err,omitempty"`
	Observations []wireObs `json:"Observations,omitempty"`
}

const (
	codeRateLimited = "rate_limited"
	codeNotFound    = "not_found"
	codeStale       = "stale_head"
	codeOther       = "error"
)

type rateLimitHints interface {
	GetRetryAfter() time.Duration
	GetResetAt() time.Time
}

// RateLimitError is a provider rate limit reconstructed from the wire, or
// raised locally while the poller's cooldown is active. It satisfies the
// observer's structured retry-hint capability.
type RateLimitError struct {
	Message    string
	RetryAfter time.Duration
	ResetAt    time.Time
}

func (e *RateLimitError) Error() string { return "scmpoller: rate limited: " + e.Message }

// GetRetryAfter returns the provider-suggested wait.
func (e *RateLimitError) GetRetryAfter() time.Duration { return e.RetryAfter }

// GetResetAt returns when the provider limit resets, if known.
func (e *RateLimitError) GetResetAt() time.Time { return e.ResetAt }

type remoteError struct {
	code, msg string
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Is(target error) bool {
	switch e.code {
	case codeNotFound:
		return target == ports.ErrSCMNotFound
	case codeStale:
		return target == scmjobs.ErrStaleHead
	}
	return false
}

func encodeErr(err error) *wireErr {
	if err == nil {
		return nil
	}
	w := &wireErr{Code: codeOther, Message: err.Error()}
	var rl rateLimitHints
	switch {
	case errors.As(err, &rl):
		w.Code, w.RetryAfterNS, w.ResetAt = codeRateLimited, int64(rl.GetRetryAfter()), rl.GetResetAt()
	case errors.Is(err, ports.ErrSCMNotFound):
		w.Code = codeNotFound
	case errors.Is(err, scmjobs.ErrStaleHead):
		w.Code = codeStale
	}
	return w
}

func decodeErr(w *wireErr) error {
	if w == nil {
		return nil
	}
	if w.Code == codeRateLimited {
		return &RateLimitError{Message: w.Message, RetryAfter: time.Duration(w.RetryAfterNS), ResetAt: w.ResetAt}
	}
	return &remoteError{code: w.Code, msg: w.Message}
}

func encodeResult(r scmjobs.Result) *wireResult {
	w := &wireResult{Result: r, Err: encodeErr(r.Err)}
	w.Result.Err = nil
	w.Result.Observations = nil
	for _, o := range r.Observations {
		e := encodeErr(o.Error)
		o.Error = nil
		w.Observations = append(w.Observations, wireObs{SCMObservation: o, Error: e})
	}
	return w
}

func (w *wireResult) decode() scmjobs.Result {
	r := w.Result
	r.Err = decodeErr(w.Err)
	r.Observations = nil
	for _, o := range w.Observations {
		so := o.SCMObservation
		so.Error = decodeErr(o.Error)
		r.Observations = append(r.Observations, so)
	}
	return r
}

func writeFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	if len(body) > MaxFrame {
		return fmt.Errorf("%w: frame of %d bytes exceeds %d", ErrMalformed, len(body), MaxFrame)
	}
	buf := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body))) //nolint:gosec // bounded by MaxFrame above
	_, err = w.Write(append(buf, body...))
	return err
}

// readFrame reads one frame into v, rejecting an oversized length, unknown
// fields and trailing data.
func readFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > MaxFrame {
		return fmt.Errorf("%w: frame length %d", ErrMalformed, n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing data", ErrMalformed)
	}
	return nil
}
