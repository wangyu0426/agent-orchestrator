package compatwire

import "fmt"

// Outcome is the closed set of answers a peer may give to a request.
type Outcome string

// The outcomes keep durable acceptance, proven application and uncertainty
// distinct. Only OutcomeApplied, with a receipt, proves that an effect happened.
// A rejection means this request changed nothing. It does not prove that an
// earlier request for the same operation changed nothing.
const (
	OutcomeAccepted     Outcome = "accepted"
	OutcomeApplied      Outcome = "applied"
	OutcomeStale        Outcome = "stale"
	OutcomeIncompatible Outcome = "incompatible"
	OutcomeBusy         Outcome = "busy"
	OutcomeDenied       Outcome = "denied"
	OutcomeUnknown      Outcome = "unknown"
)

// Code is a stable machine-readable rejection reason.
type Code string

// Rejection codes. Each belongs to exactly one outcome; see Code.Outcome.
const (
	CodeUnknownFrame      Code = "unknown_frame"
	CodeUnexpectedFrame   Code = "unexpected_frame"
	CodeOversizedFrame    Code = "oversized_frame"
	CodeTruncatedFrame    Code = "truncated_frame"
	CodeMalformed         Code = "malformed_message"
	CodeUnknownMandatory  Code = "unknown_mandatory_feature"
	CodeDisjointRange     Code = "disjoint_range"
	CodeNoCommonProtocol  Code = "no_common_protocol"
	CodeNoTestedTuple     Code = "no_mutually_tested_tuple"
	CodeProtocolMismatch  Code = "protocol_mismatch"
	CodeWrongRole         Code = "wrong_role"
	CodePeerMismatch      Code = "peer_mismatch"
	CodeReflectedHello    Code = "reflected_hello"
	CodeDigestMismatch    Code = "payload_digest_mismatch"
	CodeDigestConflict    Code = "operation_digest_conflict"
	CodeAuthorityMismatch Code = "authority_mismatch"
	CodeExpired           Code = "expired"
	CodePriorUnavailable  Code = "prior_status_unavailable"
	CodeUnknownOutcome    Code = "unknown_outcome"
)

// Outcome returns the class of c. An unrecognized code is unknown, which holds.
func (c Code) Outcome() Outcome {
	switch c {
	case CodeUnknownFrame, CodeUnexpectedFrame, CodeOversizedFrame,
		CodeTruncatedFrame, CodeMalformed, CodeUnknownMandatory,
		CodeDisjointRange, CodeNoCommonProtocol, CodeNoTestedTuple,
		CodeProtocolMismatch:
		return OutcomeIncompatible
	case CodeWrongRole, CodePeerMismatch, CodeReflectedHello,
		CodeDigestMismatch, CodeDigestConflict:
		return OutcomeDenied
	case CodeAuthorityMismatch, CodeExpired:
		return OutcomeStale
	default:
		return OutcomeUnknown
	}
}

// Error is a protocol rejection. Detail is for local logs and is never sent.
type Error struct {
	Outcome Outcome
	Code    Code
	Detail  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("local wire: %s (%s): %s", e.Code, e.Outcome, e.Detail)
}

func reject(code Code, format string, args ...any) *Error {
	return &Error{Outcome: code.Outcome(), Code: code, Detail: fmt.Sprintf(format, args...)}
}
