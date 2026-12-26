package conpty

import (
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"
)

// TestLegacyFrameTranscript pins one frame of every existing type. Hosts
// running an older binary depend on these exact bytes.
func TestLegacyFrameTranscript(t *testing.T) {
	transcript := []struct {
		wire    string
		msgType byte
		payload string
	}{
		{"01000000046f75740a", MsgTerminalData, "out\n"},
		{"02000000036c730d", MsgTerminalInput, "ls\r"},
		{"03000000157b22636f6c73223a38302c22726f7773223a32347d", MsgResize, `{"cols":80,"rows":24}`},
		{"040000000c7b226c696e6573223a35307d", MsgGetOutputReq, `{"lines":50}`},
		{"05000000026f6b", MsgGetOutputRes, "ok"},
		{"0600000000", MsgStatusReq, ""},
		{"070000002b7b22616c697665223a747275652c22706964223a34322c2270726f746f636f6c56657273696f6e223a357d", MsgStatusRes, `{"alive":true,"pid":42,"protocolVersion":5}`},
		{"0800000000", MsgKillReq, ""},
		{"090000000c7b226c696e6573223a35307d", MsgGetStyledOutputReq, `{"lines":50}`},
		{"0a000000041b5b306d", MsgGetStyledOutputRes, "\x1b[0m"},
		{"0b00000000", MsgWatchForegroundReq, ""},
		{"0c000000167b2270676964223a372c2262757379223a747275657d", MsgForegroundState, `{"pgid":7,"busy":true}`},
		{"0d00000000", MsgWatchTitleReq, ""},
		{"0e0000000d7b227469746c65223a2278227d", MsgTitleState, `{"title":"x"}`},
		{"0f00000000", MsgKillAck, ""},
	}
	var stream []byte
	for _, line := range transcript {
		frame, err := EncodeMessage(line.msgType, []byte(line.payload))
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(frame); got != line.wire {
			t.Errorf("frame 0x%02x = %s, want %s", line.msgType, got, line.wire)
		}
		stream = append(stream, frame...)
	}
	var got []collected
	NewMessageParser(collect(&got)).Feed(stream)
	if len(got) != len(transcript) {
		t.Fatalf("parsed %d frames, want %d", len(got), len(transcript))
	}
	for i, line := range transcript {
		if got[i].typ != line.msgType || string(got[i].payload) != line.payload {
			t.Errorf("frame %d = 0x%02x %q", i, got[i].typ, got[i].payload)
		}
	}
}

// TestLegacyHostSkipsCompatwireFrames sends new-protocol frames to a host that
// predates them. It must ignore them and keep answering on the connection.
func TestLegacyHostSkipsCompatwireFrames(t *testing.T) {
	f := startServe(t, 190)
	defer f.cancel()
	c := newTestClient(t, f.addr)
	defer c.close()

	// The new-protocol hello, reject, request and reply frames, each with
	// payload {"cols":1,"rows":1}. The bytes were captured from
	// compatwire.EncodeFrame at tag archive/execution-os-v2 (commit 7b66eb962),
	// before that package was deleted.
	for _, wire := range []string{
		"a1000000137b22636f6c73223a312c22726f7773223a317d",
		"a2000000137b22636f6c73223a312c22726f7773223a317d",
		"a3000000137b22636f6c73223a312c22726f7773223a317d",
		"a4000000137b22636f6c73223a312c22726f7773223a317d",
	} {
		frame, err := hex.DecodeString(wire)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.conn.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.send(MsgStatusReq, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-c.frameC:
		var status StatusPayload
		if err := json.Unmarshal(frame.payload, &status); err != nil {
			t.Fatal(err)
		}
		if frame.typ != MsgStatusRes || !status.Alive || status.PID != 190 {
			t.Fatalf("status = 0x%02x %+v", frame.typ, status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("legacy host stopped answering")
	}
	if resizes := f.pty.resizeSnapshot(); len(resizes) != 0 {
		t.Fatalf("new frames reached the PTY: %+v", resizes)
	}
}
