package compatwire

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// The expected canonical text and digests in testdata/conformance were produced
// by a separate Python implementation of the documented rules, not by this
// package.
func loadVectors[T any](t *testing.T, name string) []T {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "conformance", name))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []T
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) == 0 {
		t.Fatalf("%s has no vectors", name)
	}
	return vectors
}

func requireCode(t *testing.T, err error, want Code) {
	t.Helper()
	var protocolErr *Error
	if !errors.As(err, &protocolErr) {
		t.Fatalf("error = %v, want code %s", err, want)
	}
	if protocolErr.Code != want || protocolErr.Outcome != want.Outcome() {
		t.Fatalf("error = %v, want %s (%s)", err, want, want.Outcome())
	}
}

func TestConformanceCanonical(t *testing.T) {
	for _, v := range loadVectors[struct {
		Name       string
		Input      string
		Canonical  string
		BodyDigest string `json:"body_digest"`
		Error      bool
	}](t, "canonical.json") {
		t.Run(v.Name, func(t *testing.T) {
			got, err := Canonicalize([]byte(v.Input))
			if v.Error {
				if err == nil {
					t.Fatalf("accepted as %s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != v.Canonical {
				t.Fatalf("canonical = %s, want %s", got, v.Canonical)
			}
			if d := digest(digestDomainBody, got); d != v.BodyDigest {
				t.Fatalf("digest = %s, want %s", d, v.BodyDigest)
			}
			again, err := Canonicalize(got)
			if err != nil || !bytes.Equal(again, got) {
				t.Fatalf("not idempotent: %s, %v", again, err)
			}
		})
	}
}

func TestConformanceFrames(t *testing.T) {
	for _, v := range loadVectors[struct {
		Name    string
		WireHex string `json:"wire_hex"`
		Type    byte
		Payload string
		Error   Code
	}](t, "frames.json") {
		t.Run(v.Name, func(t *testing.T) {
			wire, err := hex.DecodeString(v.WireHex)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := ReadFrame(bytes.NewReader(wire))
			if v.Error != "" {
				requireCode(t, err, v.Error)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if frame.Type != FrameType(v.Type) || string(frame.Payload) != v.Payload {
				t.Fatalf("frame = %x %q", frame.Type, frame.Payload)
			}
			encoded, err := EncodeFrame(frame)
			if err != nil || !bytes.Equal(encoded, wire) {
				t.Fatalf("encoded = %x, %v", encoded, err)
			}
		})
	}
}

type negotiationVector struct {
	Name              string
	Local             json.RawMessage
	Remote            json.RawMessage
	AuthenticatedPeer Role `json:"authenticated_peer"`
	Selected          *Tuple
	Error             Code
}

func TestConformanceNegotiation(t *testing.T) {
	for _, v := range loadVectors[negotiationVector](t, "negotiation.json") {
		t.Run(v.Name, func(t *testing.T) {
			local, err := DecodeHello(v.Local)
			if err != nil {
				t.Fatalf("local hello: %v", err)
			}
			remote, err := DecodeHello(v.Remote)
			var session *Session
			if err == nil {
				session, err = Negotiate(local, remote, v.AuthenticatedPeer)
			}
			if v.Error != "" {
				requireCode(t, err, v.Error)
				if session != nil {
					t.Fatal("rejected negotiation returned a session")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !session.Tuple().equal(*v.Selected) {
				t.Fatalf("selected %+v, want %+v", session.Tuple(), *v.Selected)
			}
			mirror, err := Negotiate(remote, local, local.Role)
			if err != nil || !mirror.Tuple().equal(*v.Selected) {
				t.Fatalf("peer selected %+v, %v", mirror, err)
			}
		})
	}
}

// vectorSessions returns both ends of the "same version" negotiation, which the
// request and reply vectors run in.
func vectorSessions(t *testing.T) (controller, host *Session) {
	t.Helper()
	v := loadVectors[negotiationVector](t, "negotiation.json")[0]
	return sessionPair(t, decodeHello(t, v.Local), decodeHello(t, v.Remote))
}

func decodeHello(t *testing.T, payload []byte) Hello {
	t.Helper()
	h, err := DecodeHello(payload)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func sessionPair(t *testing.T, a, b Hello) (left, right *Session) {
	t.Helper()
	left, err := Negotiate(a, b, b.Role)
	if err != nil {
		t.Fatal(err)
	}
	right, err = Negotiate(b, a, a.Role)
	if err != nil {
		t.Fatal(err)
	}
	return left, right
}

func TestConformanceRequests(t *testing.T) {
	controller, host := vectorSessions(t)
	for _, v := range loadVectors[struct {
		Name      string
		Payload   string
		Now       int64 `json:"now_unix_ms"`
		Authority Authority
		Prior     *struct {
			OperationDigest string `json:"operation_digest"`
			Outcome         Outcome
			Receipt         string
		}
		OperationDigest string `json:"operation_digest"`
		Duplicate       bool
		Error           Code
	}](t, "requests.json") {
		t.Run(v.Name, func(t *testing.T) {
			var prior *Prior
			if v.Prior != nil {
				prior = &Prior{OperationDigest: v.Prior.OperationDigest, Outcome: v.Prior.Outcome, Receipt: v.Prior.Receipt}
			}
			// The mutation stands for whatever a consumer does with a fresh request.
			mutations := 0
			admitted, err := host.Admit(context.Background(), []byte(v.Payload), Admission{
				Authority: v.Authority,
				Now:       func() time.Time { return time.UnixMilli(v.Now) },
				Lookup:    func(context.Context, Envelope) (*Prior, error) { return prior, nil },
			})
			if err == nil && admitted.Prior == nil {
				mutations++
			}
			if v.Error != "" {
				requireCode(t, err, v.Error)
				if mutations != 0 || !reflect.DeepEqual(admitted, Admitted{}) {
					t.Fatalf("rejected request leaked %+v", admitted)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if admitted.OperationDigest != v.OperationDigest || (admitted.Prior != nil) != v.Duplicate {
				t.Fatalf("admitted = %+v", admitted)
			}
			if v.Duplicate && (mutations != 0 || admitted.Prior != prior) {
				t.Fatal("duplicate did not return the prior status")
			}
			encoded, err := controller.EncodeRequest(admitted.Envelope)
			if err != nil {
				t.Fatal(err)
			}
			want, err := Canonicalize([]byte(v.Payload))
			if err != nil || !bytes.Equal(encoded, want) {
				t.Fatalf("encoded = %s\nwant %s (%v)", encoded, want, err)
			}
		})
	}
}

func TestConformanceReplies(t *testing.T) {
	controller, host := vectorSessions(t)
	for _, v := range loadVectors[struct {
		Name    string
		Request string
		Payload string
		Outcome Outcome
		Error   Code
	}](t, "replies.json") {
		t.Run(v.Name, func(t *testing.T) {
			var request Envelope
			if err := json.Unmarshal([]byte(v.Request), &request); err != nil {
				t.Fatal(err)
			}
			reply, err := controller.DecodeReply([]byte(v.Payload), request)
			if v.Error != "" {
				requireCode(t, err, v.Error)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if reply.Outcome != v.Outcome {
				t.Fatalf("outcome = %s, want %s", reply.Outcome, v.Outcome)
			}
			encoded, err := host.EncodeReply(reply)
			if err != nil || string(encoded) != v.Payload {
				t.Fatalf("encoded = %s, %v", encoded, err)
			}
		})
	}
}
