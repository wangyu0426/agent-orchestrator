package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// #165: a nil *os.File stored in exec.Cmd's io.Writer fields is a typed nil,
// which makes os/exec start the child with that descriptor closed. Unset streams
// must stay untyped nil so os/exec substitutes /dev/null.
func TestDetachedCommandLeavesUnsetStreamsUntypedNil(t *testing.T) {
	cmd := detachedCommand(processStartConfig{Path: "/some/agent-orchestrator.AppImage", Args: []string{"--installed-via=npm-bootstrap"}})
	if cmd.Stdin != nil {
		t.Fatalf("Stdin = %#v, want untyped nil", cmd.Stdin)
	}
	if cmd.Stdout != nil {
		t.Fatalf("Stdout = %#v, want untyped nil (a typed-nil *os.File closes the child's fd 1)", cmd.Stdout)
	}
	if cmd.Stderr != nil {
		t.Fatalf("Stderr = %#v, want untyped nil (a typed-nil *os.File closes the child's fd 2)", cmd.Stderr)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr = nil, want the detached session/process-group attributes")
	}
}

func TestDetachedCommandKeepsExplicitStreams(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "out.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	cmd := detachedCommand(processStartConfig{Path: "x", Stdout: out, Stderr: out})
	if got, ok := cmd.Stdout.(*os.File); !ok || got != out {
		t.Fatalf("Stdout = %#v, want the configured file", cmd.Stdout)
	}
	if got, ok := cmd.Stderr.(*os.File); !ok || got != out {
		t.Fatalf("Stderr = %#v, want the configured file", cmd.Stderr)
	}
}
