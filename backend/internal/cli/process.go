package cli

import (
	"io"
	"os"
	"os/exec"
)

type processStartConfig struct {
	Path   string
	Args   []string
	Env    []string
	Stdout *os.File
	Stderr *os.File
}

func startProcess(cfg processStartConfig) error {
	cmd := detachedCommand(cfg)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// detachedCommand builds the exec.Cmd for startProcess. Every standard stream
// the caller leaves unset must reach os/exec as an untyped nil so it opens
// /dev/null for it. Assigning a nil *os.File straight into the io.Writer field
// stores a typed nil, which os/exec passes through as "no file" and the child
// starts with that descriptor closed (#165).
//
// A child started with fds 1 and 2 closed is not merely quiet. Its next pipe()
// or open() reuses them: the AppImage runtime puts its FUSE keepalive pipe on
// fds 1/2, fuse_daemonize() then replaces them with /dev/null, and the
// keepalive thread spins writing to /dev/null forever instead of noticing that
// the app exited, leaking a mounted runtime that burns one CPU.
func detachedCommand(cfg processStartConfig) *exec.Cmd {
	cmd := exec.Command(cfg.Path, cfg.Args...) //nolint:forbidigo // foreground CLI process must inherit the caller's console.
	cmd.Env = cfg.Env
	cmd.Stdin = nil // /dev/null; the detached child never reads the launcher's terminal.
	cmd.Stdout = fileWriter(cfg.Stdout)
	cmd.Stderr = fileWriter(cfg.Stderr)
	// Detach the child into its own session/process group so a Ctrl-C in the
	// launcher's terminal doesn't also SIGINT it (it would otherwise share the
	// launcher's group).
	cmd.SysProcAttr = detachSysProcAttr()
	return cmd
}

// fileWriter converts an optional *os.File to an io.Writer without creating a
// typed nil: a nil file yields a nil interface.
func fileWriter(f *os.File) io.Writer {
	if f == nil {
		return nil
	}
	return f
}
