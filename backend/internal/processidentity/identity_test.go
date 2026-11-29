package processidentity

import (
	"errors"
	"testing"
)

func TestInspectProcessIdentityEvidence(t *testing.T) {
	oldBoot, oldStart := readBootID, readProcessStart
	t.Cleanup(func() { readBootID, readProcessStart = oldBoot, oldStart })
	readBootID = func() (string, error) { return "boot-current", nil }

	for _, tc := range []struct {
		name     string
		start    string
		startErr error
		expected Identity
		want     Evidence
	}{
		{name: "exact live process", start: "ticks-12", expected: Identity{BootID: "boot-current", StartTime: "ticks-12"}, want: Exact},
		{name: "pid reused on same boot", start: "ticks-99", expected: Identity{BootID: "boot-current", StartTime: "ticks-12"}, want: PIDReused},
		{name: "missing same boot remains unresolved", startErr: errProcessMissing, expected: Identity{BootID: "boot-current", StartTime: "ticks-12"}, want: Missing},
		{name: "legacy identity remains unresolved", start: "ticks-12", expected: Identity{StartTime: "ticks-12"}, want: Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readProcessStart = func(int) (string, error) { return tc.start, tc.startErr }
			if got := Inspect(41, tc.expected); got != tc.want {
				t.Fatalf("Inspect() = %q, want %q", got, tc.want)
			}
		})
	}

	readProcessStart = func(int) (string, error) { return "ticks-99", nil }
	if got := Inspect(41, Identity{BootID: "boot-previous", StartTime: "ticks-12"}); got != PreviousBoot {
		t.Fatalf("different-boot PID reuse = %q, want %q", got, PreviousBoot)
	}
	readBootID = func() (string, error) { return "", errors.New("boot identity unavailable") }
	if got := Inspect(41, Identity{BootID: "boot-current", StartTime: "ticks-12"}); got != Unknown {
		t.Fatalf("unavailable boot evidence = %q, want %q", got, Unknown)
	}
}
