package persistenthost

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// TestLegacyControlTranscript pins the version 1 control lines. Hosts running
// an older binary depend on these exact bytes.
func TestLegacyControlTranscript(t *testing.T) {
	for wire, message := range map[string]any{
		`{"version":1,"token":"t0k","action":"attach"}`:                    &hello{},
		`{"version":1,"token":"t0k","action":"shutdown"}`:                  &hello{},
		`{"version":1,"token":"t0k","action":"shutdown","quickStop":true}`: &hello{},
		`{"ok":true}`:                                   &helloResponse{},
		`{"ok":true,"nextRequestId":12}`:                &helloResponse{},
		`{"ok":false,"error":"chat host incompatible"}`: &helloResponse{},
		`{"ok":true,"acpState":{"sessionId":"native-1","activePrompt":true,"pendingResultEventId":"e1"}}`: &helloResponse{},
	} {
		if err := json.Unmarshal([]byte(wire), message); err != nil {
			t.Fatalf("decode %s: %v", wire, err)
		}
		got, err := json.Marshal(message)
		if err != nil || string(got) != wire {
			t.Errorf("transcript changed: %s, %v\nwant %s", got, err, wire)
		}
	}
}

// compatwireHello is a new-protocol hello frame with payload
// {"hello_version":1}. The bytes were captured from compatwire.EncodeFrame at
// tag archive/execution-os-v2 (commit 7b66eb962), before that package was
// deleted.
const compatwireHello = "a1000000137b2268656c6c6f5f76657273696f6e223a317d"

// TestLegacyHostSurvivesCompatwireHello sends a new-protocol hello to a host
// that predates it. The host must drop only that connection.
func TestLegacyHostSurvivesCompatwireHello(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{SessionID: "project-190", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"}}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)

	conn, err := net.Dial("tcp", d.Address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	frame, err := hex.DecodeString(compatwireHello)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(conn)
	var netErr net.Error
	if len(reply) != 0 || (errors.As(err, &netErr) && netErr.Timeout()) {
		t.Fatalf("legacy host answered %q, %v; want a closed connection", reply, err)
	}

	transport, err := attach(context.Background(), d, true)
	if err != nil {
		t.Fatalf("legacy attach after rejected hello: %v", err)
	}
	if requestProviderPID(t, transport, 1, "pid") == 0 {
		t.Fatal("provider did not answer")
	}
	_ = transport.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatal(err)
	}
	<-done
}
