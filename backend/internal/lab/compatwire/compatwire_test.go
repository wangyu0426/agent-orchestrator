package compatwire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func testHellos(t *testing.T) (controller, host Hello) {
	t.Helper()
	v := loadVectors[negotiationVector](t, "negotiation.json")[0]
	return decodeHello(t, v.Local), decodeHello(t, v.Remote)
}

func testEnvelope() Envelope {
	return Envelope{
		Method: "chat.deliver", MethodVersion: 1, RequestID: "req-1", EffectID: "effect-1", Subject: "session:demo-1",
		Authority: Authority{Incarnation: "inc-1", Epoch: 7}, DeadlineUnixMS: 2000, Body: json.RawMessage(`{"n":1}`),
	}
}

func testAdmission(prior *Prior) Admission {
	return Admission{
		Authority: Authority{Incarnation: "inc-1", Epoch: 7},
		Now:       func() time.Time { return time.UnixMilli(1000) },
		Lookup:    func(context.Context, Envelope) (*Prior, error) { return prior, nil },
	}
}

func handshake(t *testing.T, controller, host Hello) (left, right *Session, leftErr, rightErr error) {
	t.Helper()
	a, b := net.Pipe()
	defer func() { _, _ = a.Close(), b.Close() }()
	var wg sync.WaitGroup
	wg.Go(func() { right, rightErr = Respond(context.Background(), b, host, controller.Role) })
	left, leftErr = Initiate(context.Background(), a, controller, host.Role)
	wg.Wait()
	return left, right, leftErr, rightErr
}

// TestAdjacentVersionsRoundTrip runs hello, request and reply over a connection
// for every compatible pair in the negotiation vectors.
func TestAdjacentVersionsRoundTrip(t *testing.T) {
	for _, v := range loadVectors[negotiationVector](t, "negotiation.json") {
		if v.Error != "" {
			continue
		}
		t.Run(v.Name, func(t *testing.T) {
			controller, host, err, hostErr := handshake(t, decodeHello(t, v.Local), decodeHello(t, v.Remote))
			if err != nil || hostErr != nil {
				t.Fatalf("handshake: %v, %v", err, hostErr)
			}
			if !controller.Tuple().equal(*v.Selected) || !host.Tuple().equal(*v.Selected) {
				t.Fatalf("selected %+v and %+v", controller.Tuple(), host.Tuple())
			}
			request := testEnvelope()
			payload, err := controller.EncodeRequest(request)
			if err != nil {
				t.Fatal(err)
			}
			frame := throughWire(t, Frame{Type: FrameRequest, Payload: payload})
			admitted, err := host.Admit(context.Background(), frame.Payload, testAdmission(nil))
			if err != nil {
				t.Fatal(err)
			}
			payload, err = host.EncodeReply(Reply{
				RequestID: request.RequestID, Outcome: OutcomeApplied,
				OperationDigest: admitted.OperationDigest, Receipt: "receipt-1",
			})
			if err != nil {
				t.Fatal(err)
			}
			reply, err := controller.DecodeReply(throughWire(t, Frame{Type: FrameReply, Payload: payload}).Payload, request)
			if err != nil || reply.Receipt != "receipt-1" {
				t.Fatalf("reply = %+v, %v", reply, err)
			}
		})
	}
}

func throughWire(t *testing.T, frame Frame) Frame {
	t.Helper()
	wire, err := EncodeFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(iotest.OneByteReader(bytes.NewReader(wire)))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestHandshakeTellsPeerWhyItWasRejected(t *testing.T) {
	controller, host := testHellos(t)
	controller.Capabilities["quarantine.v9"] = LevelRange{Min: 1, Max: 1}
	controller.Mandatory = append(controller.Mandatory, "quarantine.v9")
	left, right, leftErr, rightErr := handshake(t, controller, host)
	if left != nil || right != nil {
		t.Fatal("rejected handshake returned a session")
	}
	requireCode(t, leftErr, CodeUnknownMandatory)
	requireCode(t, rightErr, CodeUnknownMandatory)
}

func TestHandshakeRejectsRequestBeforeHello(t *testing.T) {
	_, host := testHellos(t)
	a, b := net.Pipe()
	defer func() { _, _ = a.Close(), b.Close() }()
	go func() {
		_ = writeFrame(a, Frame{Type: FrameRequest, Payload: []byte("{}")})
		_, _ = io.Copy(io.Discard, a)
	}()
	_, err := Respond(context.Background(), b, host, RoleController)
	requireCode(t, err, CodeUnexpectedFrame)
}

func TestHandshakeHonorsContext(t *testing.T) {
	controller, _ := testHellos(t)
	for name, start := range map[string]func(context.Context, Conn) (*Session, error){
		"initiate": func(ctx context.Context, c Conn) (*Session, error) {
			return Initiate(ctx, c, controller, RoleChatHost)
		},
		"respond": func(ctx context.Context, c Conn) (*Session, error) {
			return Respond(ctx, c, controller, RoleChatHost)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := net.Pipe()
			defer func() { _, _ = a.Close(), b.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(20*time.Millisecond, cancel)
			if session, err := start(ctx, a); !errors.Is(err, context.Canceled) || session != nil {
				t.Fatalf("session = %v, error = %v", session, err)
			}
		})
	}
}

func TestHandshakeClearsDeadline(t *testing.T) {
	controller, host := testHellos(t)
	a, b := net.Pipe()
	defer func() { _, _ = a.Close(), b.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	done := make(chan error, 1)
	go func() {
		_, err := Respond(ctx, b, host, RoleController)
		done <- err
	}()
	if _, err := Initiate(ctx, a, controller, RoleChatHost); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cancel()
	go func() { _, _ = a.Write([]byte("x")) }()
	if _, err := io.ReadFull(b, make([]byte, 1)); err != nil {
		t.Fatalf("connection unusable after handshake: %v", err)
	}
}

func TestReadFrameStopsAtBoundary(t *testing.T) {
	wire, err := EncodeFrame(Frame{Type: FrameHello, Payload: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(append(wire, 'x'))
	if _, err := ReadFrame(r); err != nil {
		t.Fatal(err)
	}
	if r.Len() != 1 {
		t.Fatalf("%d bytes left, want 1", r.Len())
	}
	if _, err := ReadFrame(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Fatalf("empty stream error = %v", err)
	}
	for cut := 1; cut < len(wire); cut++ {
		_, err := ReadFrame(bytes.NewReader(wire[:cut]))
		requireCode(t, err, CodeTruncatedFrame)
	}
	if _, err := ReadFrame(iotest.ErrReader(io.ErrClosedPipe)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("transport error = %v", err)
	}
}

func TestFrameLimits(t *testing.T) {
	for _, frameType := range []FrameType{FrameHello, FrameReject, FrameRequest, FrameReply} {
		limit, _ := frameType.limit()
		frame := throughLimit(t, frameType, int(limit))
		if len(frame.Payload) != int(limit) {
			t.Fatalf("payload = %d bytes", len(frame.Payload))
		}
		_, err := EncodeFrame(Frame{Type: frameType, Payload: make([]byte, limit+1)})
		requireCode(t, err, CodeOversizedFrame)

		// Only the header is supplied: rejection must not wait for the payload.
		header := binary.BigEndian.AppendUint32([]byte{byte(frameType)}, limit+1)
		_, err = ReadFrame(bytes.NewReader(header))
		requireCode(t, err, CodeOversizedFrame)
	}
}

func throughLimit(t *testing.T, frameType FrameType, size int) Frame {
	t.Helper()
	wire, err := EncodeFrame(Frame{Type: frameType, Payload: make([]byte, size)})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := ReadFrame(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestBodyLimit(t *testing.T) {
	controller, host := vectorSessions(t)
	e := testEnvelope()
	e.Body = json.RawMessage(`"` + strings.Repeat("x", MaxBody-2) + `"`)
	payload, err := controller.EncodeRequest(e)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Admit(context.Background(), payload, testAdmission(nil)); err != nil {
		t.Fatal(err)
	}
	e.Body = json.RawMessage(`"` + strings.Repeat("x", MaxBody-1) + `"`)
	_, err = controller.EncodeRequest(e)
	requireCode(t, err, CodeMalformed)
	_, err = host.Admit(context.Background(), bytes.Replace(payload, []byte("xx"), []byte("xxx"), 1), testAdmission(nil))
	requireCode(t, err, CodeMalformed)
}

func TestAdmitHoldsWhenPriorStatusIsUnknown(t *testing.T) {
	controller, host := vectorSessions(t)
	payload, err := controller.EncodeRequest(testEnvelope())
	if err != nil {
		t.Fatal(err)
	}
	failing := testAdmission(nil)
	failing.Lookup = func(context.Context, Envelope) (*Prior, error) { return nil, errors.New("store closed") }
	missing := testAdmission(nil)
	missing.Lookup = nil
	for _, a := range []Admission{failing, missing} {
		_, err := host.Admit(context.Background(), payload, a)
		requireCode(t, err, CodePriorUnavailable)
	}
}

func TestSessionIsSafeForConcurrentUse(t *testing.T) {
	controller, host := vectorSessions(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				payload, err := controller.EncodeRequest(testEnvelope())
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := host.Admit(context.Background(), payload, testAdmission(nil)); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestSelectionIgnoresTestedOrder checks that both sides agree whatever order
// each lists its tuples in, including tuples that differ only in capabilities.
func TestSelectionIgnoresTestedOrder(t *testing.T) {
	controller, host := testHellos(t)
	for _, h := range []*Hello{&controller, &host} {
		h.Mandatory = nil
		h.Tested = append(h.Tested,
			Tuple{Protocol: Version{Major: 1, Minor: 1}},
			Tuple{Protocol: Version{Major: 1, Minor: 1}, Capabilities: map[string]uint32{"stop.urgent": 1}},
			Tuple{Protocol: Version{Major: 1, Minor: 1}, Capabilities: map[string]uint32{"effect.receipt": 1}},
			Tuple{Protocol: Version{Major: 1, Minor: 1}, Capabilities: map[string]uint32{"effect.receipt": 2}},
		)
	}
	want := controller.Tested[1] // 1.1 with both capabilities
	rng := rand.New(rand.NewPCG(1, 2))
	for range 100 {
		rng.Shuffle(len(controller.Tested), func(i, j int) {
			controller.Tested[i], controller.Tested[j] = controller.Tested[j], controller.Tested[i]
		})
		left, right := sessionPair(t, controller, host)
		if !left.Tuple().equal(want) || !right.Tuple().equal(want) {
			t.Fatalf("selected %+v and %+v", left.Tuple(), right.Tuple())
		}
	}
}

func TestIsFrameLeavesLegacyBytesUnread(t *testing.T) {
	for wire, want := range map[string]bool{
		"\xa1\x00\x00\x00\x02{}":     true,
		"{\"version\":1}\n":          false,
		"\x06\x00\x00\x00\x00":       false,
		"\x01\x00\x00\x00\x02\xa1hi": false,
	} {
		r := bufio.NewReader(strings.NewReader(wire))
		got, err := IsFrame(r)
		if err != nil || got != want {
			t.Fatalf("IsFrame(%q) = %v, %v", wire, got, err)
		}
		if rest, err := io.ReadAll(r); err != nil || string(rest) != wire {
			t.Fatalf("IsFrame consumed input: %q, %v", rest, err)
		}
	}
}

func FuzzReadFrameAndDecode(f *testing.F) {
	f.Add([]byte("\xa1\x00\x00\x00\x02{}"))
	f.Add([]byte("\xa3\x00\x00\x00\x07{\"a\":1}"))
	f.Fuzz(func(t *testing.T, wire []byte) {
		frame, err := ReadFrame(bytes.NewReader(wire))
		if err != nil {
			return
		}
		if again, err := EncodeFrame(frame); err != nil || !bytes.HasPrefix(wire, again) {
			t.Fatalf("frame did not round-trip: %v", err)
		}
		if h, err := DecodeHello(frame.Payload); err == nil {
			if _, err := EncodeHello(h); err != nil {
				t.Fatalf("decoded hello does not encode: %v", err)
			}
		}
	})
}

func FuzzCanonicalize(f *testing.F) {
	f.Add([]byte(`{"b":[1,"\ud83d\ude00"],"a":null}`))
	f.Add([]byte(`"\ud800"`))
	f.Fuzz(func(t *testing.T, data []byte) {
		once, err := Canonicalize(data)
		if err != nil {
			return
		}
		twice, err := Canonicalize(once)
		if err != nil || !bytes.Equal(once, twice) {
			t.Fatalf("not stable: %q then %q, %v", once, twice, err)
		}
		var a, b any
		if json.Unmarshal(data, &a) != nil || json.Unmarshal(once, &b) != nil {
			t.Fatal("canonical form is not the JSON it came from")
		}
	})
}
