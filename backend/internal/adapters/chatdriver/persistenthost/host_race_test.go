//go:build !windows

package persistenthost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

// Concurrent daemons can observe the same prior-boot descriptor before either
// starts its replacement. The launch lock admits one provider host, and the
// second daemon attaches after the first controller releases it.
func TestConcurrentPriorBootRecoveryStartsOneHost(t *testing.T) {
	oldInspector := inspectProcessIdentity
	inspectProcessIdentity = func(pid int, identity processidentity.Identity) processidentity.Evidence {
		if identity.BootID == "previous-test-boot" {
			return processidentity.PreviousBoot
		}
		return oldInspector(pid, identity)
	}
	t.Cleanup(func() { inspectProcessIdentity = oldInspector })

	dataDir := t.TempDir()
	sessionID := "stale-race"
	startLog := filepath.Join(t.TempDir(), "providers.log")
	cfg := Config{SessionID: sessionID, DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_START_LOG="+startLog),
		Argv: []string{"/bin/sh", "-c", `echo $$ >> "$AO_START_LOG"; exec cat`}}
	stale := Descriptor{
		Version: ProtocolVersion, SessionID: sessionID,
		Address: "127.0.0.1:1", Token: "stale", PID: 2147483647,
		HostIdentity: processidentity.Identity{BootID: "previous-test-boot", StartTime: "1"},
	}
	if err := writeDescriptor(dataDir, stale); err != nil {
		t.Fatal(err)
	}

	type result struct {
		transport *Transport
		err       error
	}
	results := make(chan result, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 2; i++ {
		go func() {
			transport, err := ConnectOrStart(ctx, cfg)
			results <- result{transport: transport, err: err}
		}()
	}

	var first result
	select {
	case first = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("first recovery did not attach to replacement host")
	}
	if first.err != nil {
		t.Fatalf("first recovery: %v", first.err)
	}
	d := awaitDescriptor(t, dataDir, sessionID)
	t.Cleanup(func() { _ = Shutdown(context.Background(), dataDir, sessionID) })
	_ = first.transport.Stdin.Close()

	var second result
	select {
	case second = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("second recovery did not attach after controller release")
	}
	if second.err != nil {
		t.Fatalf("second recovery: %v", second.err)
	}
	_ = second.transport.Stdin.Close()
	if current := awaitDescriptor(t, dataDir, sessionID); current.PID != d.PID {
		t.Fatalf("replacement host changed during recovery: first=%d second=%d", d.PID, current.PID)
	}

	var b []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		var readErr error
		b, readErr = os.ReadFile(startLog)
		if readErr == nil && len(strings.Fields(string(b))) > 0 {
			break
		}
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			t.Fatal(readErr)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	starts := strings.Fields(string(b))
	if len(starts) != 1 {
		t.Fatalf("concurrent recovery launched %d provider hosts, want 1: %v", len(starts), starts)
	}
}
