// Package ptyowner qualifies terminal ownership and attachment. It binds the
// registry record, PTY host birth, supervised workload and controller epoch to
// one launch, keeps attach/replay separate from input delivery, and frames a
// message as a text write followed by a separate Enter write so a partial or
// lost write is never resent on its own.
//
// It ships unwired: no runtime, daemon or reaper consults it, so the existing
// launch path (conpty, tmux, native PTY) is unchanged and remains the fallback
// for old handles. It is platform-neutral; the platform parts (PID identity
// capture, the frame writer) are injected, and tests exercise the native
// Linux/macOS PTY, Windows ConPTY and legacy tmux shapes explicitly.
//
// Rules it enforces: unknown means hold, a missing PID on the same boot is not
// death, attaching never types, and live ownership never transfers without proof.
package ptyowner
