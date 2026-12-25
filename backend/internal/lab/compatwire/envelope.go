package compatwire

import (
	"context"
	"encoding/json"
	"time"
)

// MaxBody bounds the canonical inline body. Larger payloads use a Reference.
const MaxBody = 256 << 10

// Session is the immutable result of one negotiation. It is safe for concurrent
// use. It carries no execution authority.
type Session struct {
	local     Sender
	peer      Sender
	tuple     Tuple
	peerBuild string
}

// Tuple returns the selected combination. Callers must not modify its maps.
func (s *Session) Tuple() Tuple { return s.tuple }

// Peer returns the role and instance nonce bound to the remote end.
func (s *Session) Peer() Sender { return s.peer }

// PeerBuild returns the build digest the remote end claimed. It is diagnostic,
// not provenance.
func (s *Session) PeerBuild() string { return s.peerBuild }

// Sender claims which negotiated end wrote a message. A receiver checks it
// against the peer bound to the connection.
type Sender struct {
	Role          Role   `json:"role"`
	InstanceNonce string `json:"instance_nonce"`
}

// Authority names the store incarnation and boot epoch a request acts under.
type Authority struct {
	Incarnation string `json:"incarnation"`
	Epoch       uint64 `json:"epoch"`
}

// Reference points to a payload too large or too sensitive to inline.
type Reference struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
	Size   uint64 `json:"size"`
}

// Envelope is one request. Exactly one of EffectID and ObservationID, and
// exactly one of Body and Reference, is set.
type Envelope struct {
	Protocol             Version         `json:"protocol"`
	Method               string          `json:"method"`
	MethodVersion        uint32          `json:"method_version"`
	Sender               Sender          `json:"sender"`
	RequestID            string          `json:"request_id"`
	TraceID              string          `json:"trace_id,omitempty"`
	CausationID          string          `json:"causation_id,omitempty"`
	EffectID             string          `json:"effect_id,omitempty"`
	ObservationID        string          `json:"observation_id,omitempty"`
	Subject              string          `json:"subject"`
	ExpectedRevision     string          `json:"expected_revision,omitempty"`
	Authority            Authority       `json:"authority"`
	Attempt              string          `json:"attempt,omitempty"`
	ControllerGeneration uint64          `json:"controller_generation,omitempty"`
	Stream               string          `json:"stream,omitempty"`
	Sequence             uint64          `json:"sequence,omitempty"`
	DeadlineUnixMS       int64           `json:"deadline_unix_ms"`
	Requires             []string        `json:"requires,omitempty"`
	PayloadDigest        string          `json:"payload_digest"`
	Body                 json.RawMessage `json:"body,omitempty"`
	Reference            *Reference      `json:"reference,omitempty"`
}

// EncodeRequest binds e to the session, computes its payload digest and returns
// the canonical request payload. It overwrites Protocol, Sender and
// PayloadDigest.
func (s *Session) EncodeRequest(e Envelope) ([]byte, error) {
	e.Protocol, e.Sender = s.tuple.Protocol, s.local
	var err error
	if e.PayloadDigest, err = e.computePayloadDigest(); err != nil {
		return nil, err
	}
	if err := e.validate(); err != nil {
		return nil, err
	}
	if err := s.checkRequires(e); err != nil {
		return nil, err
	}
	return encodeControl(e)
}

func (e Envelope) validate() error {
	for _, id := range []string{e.RequestID, e.Subject, e.Authority.Incarnation} {
		if !validToken(id) {
			return reject(CodeMalformed, "request_id, subject and authority.incarnation must be tokens")
		}
	}
	for _, id := range []string{e.TraceID, e.CausationID, e.EffectID, e.ObservationID, e.ExpectedRevision, e.Attempt, e.Stream} {
		if id != "" && !validToken(id) {
			return reject(CodeMalformed, "optional identifier is not a token")
		}
	}
	switch {
	case !validName(e.Method) || e.MethodVersion == 0:
		return reject(CodeMalformed, "invalid method or method version")
	case (e.EffectID == "") == (e.ObservationID == ""):
		return reject(CodeMalformed, "exactly one of effect_id and observation_id is required")
	case (e.Stream == "") != (e.Sequence == 0):
		return reject(CodeMalformed, "stream and a positive sequence go together")
	case e.Authority.Epoch == 0:
		return reject(CodeMalformed, "authority epoch must be positive")
	case e.DeadlineUnixMS <= 0:
		return reject(CodeMalformed, "deadline is required")
	case len(e.Requires) > maxHelloEntries:
		return reject(CodeMalformed, "too many required features")
	case !validDigest(e.PayloadDigest):
		return reject(CodeMalformed, "invalid payload digest")
	}
	return nil
}

func (e Envelope) computePayloadDigest() (string, error) {
	if (len(e.Body) == 0) == (e.Reference == nil) {
		return "", reject(CodeMalformed, "exactly one of body and reference is required")
	}
	if e.Reference != nil {
		if !validToken(e.Reference.ID) || !validDigest(e.Reference.Digest) {
			return "", reject(CodeMalformed, "invalid reference")
		}
		canonical, err := encodeControl(e.Reference)
		if err != nil {
			return "", err
		}
		return digest(digestDomainReference, canonical), nil
	}
	canonical, err := Canonicalize(e.Body)
	if err != nil {
		return "", reject(CodeMalformed, "body: %v", err)
	}
	if len(canonical) > MaxBody {
		return "", reject(CodeMalformed, "body is %d bytes, limit %d", len(canonical), MaxBody)
	}
	return digest(digestDomainBody, canonical), nil
}

// OperationDigest identifies what the request asks for, so reuse of an ID for
// something else is detectable. It covers the fields a retry must keep. It
// leaves out the ones a retry may change: request, trace and causation IDs,
// authority, controller generation, stream position, deadline and sender.
func (e Envelope) OperationDigest() (string, error) {
	canonical, err := encodeControl(struct {
		Method           string `json:"method"`
		MethodVersion    uint32 `json:"method_version"`
		EffectID         string `json:"effect_id,omitempty"`
		ObservationID    string `json:"observation_id,omitempty"`
		Subject          string `json:"subject"`
		ExpectedRevision string `json:"expected_revision,omitempty"`
		Attempt          string `json:"attempt,omitempty"`
		PayloadDigest    string `json:"payload_digest"`
	}{e.Method, e.MethodVersion, e.EffectID, e.ObservationID, e.Subject, e.ExpectedRevision, e.Attempt, e.PayloadDigest})
	if err != nil {
		return "", err
	}
	return digest(digestDomainOperation, canonical), nil
}

func (s *Session) checkRequires(e Envelope) error {
	for _, name := range e.Requires {
		if _, selected := s.tuple.Capabilities[name]; !selected {
			return reject(CodeUnknownMandatory, "request requires %.64q, which was not selected", name)
		}
	}
	return nil
}

// Prior is the recorded status of an operation the receiver has already seen.
type Prior struct {
	OperationDigest string
	Outcome         Outcome
	Receipt         string
}

// Admission supplies the receiver's own facts. None come from the request.
type Admission struct {
	Authority Authority
	Now       func() time.Time
	// Lookup returns the recorded status for the envelope's effect or
	// observation ID, or nil if there is none. An error means unknown.
	Lookup func(context.Context, Envelope) (*Prior, error)
}

// Admitted is a request that passed every check.
type Admitted struct {
	Envelope        Envelope
	OperationDigest string
	// Prior is set for a repeated operation. The caller must answer with it and
	// must not act again.
	Prior *Prior
}

// Admit checks a request payload without changing anything. A caller that goes
// on to mutate must repeat the authority, deadline and Prior checks in the
// transaction that claims the operation: Admit alone does not exclude a
// concurrent duplicate. It does not check sequence order either.
func (s *Session) Admit(ctx context.Context, payload []byte, a Admission) (Admitted, error) {
	var e Envelope
	if err := decodeControl(payload, true, &e); err != nil {
		return Admitted{}, err
	}
	if err := e.validate(); err != nil {
		return Admitted{}, err
	}
	if e.Protocol != s.tuple.Protocol {
		return Admitted{}, reject(CodeProtocolMismatch, "request uses %d.%d, selected %d.%d",
			e.Protocol.Major, e.Protocol.Minor, s.tuple.Protocol.Major, s.tuple.Protocol.Minor)
	}
	if err := s.checkSender(e.Sender); err != nil {
		return Admitted{}, err
	}
	if err := s.checkRequires(e); err != nil {
		return Admitted{}, err
	}
	payloadDigest, err := e.computePayloadDigest()
	if err != nil {
		return Admitted{}, err
	}
	if payloadDigest != e.PayloadDigest {
		return Admitted{}, reject(CodeDigestMismatch, "payload does not match its digest")
	}
	if e.Authority != a.Authority {
		return Admitted{}, reject(CodeAuthorityMismatch, "request epoch %d, current epoch %d", e.Authority.Epoch, a.Authority.Epoch)
	}
	operation, err := e.OperationDigest()
	if err != nil {
		return Admitted{}, err
	}
	if a.Lookup == nil || a.Now == nil {
		return Admitted{}, reject(CodePriorUnavailable, "receiver has no lookup or clock")
	}
	prior, err := a.Lookup(ctx, e)
	if err != nil {
		return Admitted{}, reject(CodePriorUnavailable, "%v", err)
	}
	if prior != nil {
		// Checked before the deadline: a late retry of finished work must learn
		// its status rather than be told only that it is stale.
		if prior.OperationDigest != operation {
			return Admitted{}, reject(CodeDigestConflict, "ID was already used for a different operation")
		}
		return Admitted{Envelope: e, OperationDigest: operation, Prior: prior}, nil
	}
	if a.Now().UnixMilli() >= e.DeadlineUnixMS {
		return Admitted{}, reject(CodeExpired, "deadline has passed")
	}
	return Admitted{Envelope: e, OperationDigest: operation}, nil
}

func (s *Session) checkSender(sender Sender) error {
	if sender.Role != s.peer.Role {
		return reject(CodeWrongRole, "message claims role %.64q, peer is %s", sender.Role, s.peer.Role)
	}
	if sender != s.peer {
		return reject(CodePeerMismatch, "message claims another instance")
	}
	return nil
}

// Reply answers one request.
type Reply struct {
	Protocol        Version `json:"protocol"`
	Sender          Sender  `json:"sender"`
	RequestID       string  `json:"request_id"`
	Outcome         Outcome `json:"outcome"`
	OperationDigest string  `json:"operation_digest,omitempty"`
	Receipt         string  `json:"receipt,omitempty"`
	Code            Code    `json:"code,omitempty"`
	RetryAfterMS    uint64  `json:"retry_after_ms,omitempty"`
}

// EncodeReply binds r to the session and returns its canonical payload. It
// overwrites Protocol and Sender.
func (s *Session) EncodeReply(r Reply) ([]byte, error) {
	r.Protocol, r.Sender = s.tuple.Protocol, s.local
	if err := r.validate(); err != nil {
		return nil, err
	}
	return encodeControl(r)
}

func (r Reply) validate() error {
	positive := r.Outcome == OutcomeAccepted || r.Outcome == OutcomeApplied
	switch r.Outcome {
	case OutcomeAccepted, OutcomeApplied, OutcomeStale, OutcomeIncompatible, OutcomeBusy, OutcomeDenied, OutcomeUnknown:
	default:
		return reject(CodeUnknownOutcome, "outcome %.64q", r.Outcome)
	}
	switch {
	case !validToken(r.RequestID):
		return reject(CodeMalformed, "invalid request_id")
	case r.OperationDigest != "" && !validDigest(r.OperationDigest), positive && r.OperationDigest == "":
		return reject(CodeMalformed, "missing or invalid operation digest")
	case (r.Outcome == OutcomeApplied) != (r.Receipt != ""), r.Receipt != "" && !validToken(r.Receipt):
		return reject(CodeMalformed, "a receipt is required for applied and only for applied")
	case positive == (r.Code != ""), r.Code != "" && !validName(string(r.Code)):
		return reject(CodeMalformed, "a code is required unless accepted or applied")
	case r.RetryAfterMS != 0 && r.Outcome != OutcomeBusy:
		return reject(CodeMalformed, "retry_after_ms is only for busy")
	}
	return nil
}

// DecodeReply checks that a reply payload came from the bound peer and answers
// request. Any error leaves the outcome of the request unknown.
func (s *Session) DecodeReply(payload []byte, request Envelope) (Reply, error) {
	var r Reply
	if err := decodeControl(payload, true, &r); err != nil {
		return Reply{}, err
	}
	if err := r.validate(); err != nil {
		return Reply{}, err
	}
	if r.Protocol != s.tuple.Protocol {
		return Reply{}, reject(CodeProtocolMismatch, "reply uses another protocol version")
	}
	if err := s.checkSender(r.Sender); err != nil {
		return Reply{}, err
	}
	if r.RequestID != request.RequestID {
		return Reply{}, reject(CodePeerMismatch, "reply answers another request")
	}
	if r.OperationDigest != "" {
		payloadDigest, err := request.computePayloadDigest()
		if err != nil {
			return Reply{}, err
		}
		request.PayloadDigest = payloadDigest
		want, err := request.OperationDigest()
		if err != nil {
			return Reply{}, err
		}
		if r.OperationDigest != want {
			return Reply{}, reject(CodeDigestConflict, "reply describes another operation")
		}
	}
	return r, nil
}
