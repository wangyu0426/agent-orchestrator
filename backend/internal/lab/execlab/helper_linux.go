//go:build linux

package execlab

import (
	"encoding/json"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const (
	envRole    = "EXECLAB_ROLE"
	envNative  = "EXECLAB_NATIVE"
	envRelease = "EXECLAB_RELEASE"
	envReady   = "EXECLAB_READY"
)

// ready is what a helper process reports once it is running.
type ready struct {
	Role    string `json:"role"`
	Release string `json:"release"`
	Native  string `json:"native,omitempty"`
	PID     int    `json:"pid"`
	ToolPID int    `json:"toolPid,omitempty"`
}

// MaybeRunHelper turns the current process into a fake controller, provider or
// tool when the fixture re-executes a release binary. Call it first in
// TestMain; it returns false for a normal test run.
func MaybeRunHelper() bool {
	role := os.Getenv(envRole)
	if role == "" {
		return false
	}
	r := ready{Role: role, Release: os.Getenv(envRelease), Native: os.Getenv(envNative), PID: os.Getpid()}
	if role == "provider" {
		tool := process.Command(os.Args[0]) //nolint:gosec // Re-executes this helper binary.
		tool.Env = append(os.Environ(), envRole+"=tool", envReady+"=")
		if err := tool.Start(); err != nil {
			os.Exit(2)
		}
		go func() { _ = tool.Wait() }()
		r.ToolPID = tool.Process.Pid
	}
	if path := os.Getenv(envReady); path != "" {
		b, _ := json.Marshal(r)
		tmp := path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) != nil || os.Rename(tmp, path) != nil {
			os.Exit(2)
		}
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	os.Exit(0)
	return true
}

func readyPath(dir, name string) string { return filepath.Join(dir, name+".ready") }
