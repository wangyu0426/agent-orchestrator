package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacity"
)

// loadCapacity reads the resident-process admission limits. Every variable is
// optional; with none set the gate is a no-op and AO behaves as before.
//
//	AO_MAX_WORKERS               global resident worker cap
//	AO_MAX_REVIEWERS             global resident reviewer cap
//	AO_MAX_WORKERS_PER_PROJECT   default per-project worker cap
//	AO_PROJECT_WORKER_CAPS       "projectA=2,projectB=0" per-project overrides (0 = unlimited)
//	AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB    pause new launches below this host-available memory
//	AO_ADMISSION_RESUME_AVAILABLE_MEMORY_MB resume level (default 125% of the pause level)
func loadCapacity() (capacity.Limits, error) {
	var l capacity.Limits
	var err error
	if l.Workers, err = nonNegativeIntEnv("AO_MAX_WORKERS"); err != nil {
		return l, err
	}
	if l.Reviewers, err = nonNegativeIntEnv("AO_MAX_REVIEWERS"); err != nil {
		return l, err
	}
	if l.ProjectWorkers, err = nonNegativeIntEnv("AO_MAX_WORKERS_PER_PROJECT"); err != nil {
		return l, err
	}
	if raw := strings.TrimSpace(os.Getenv("AO_PROJECT_WORKER_CAPS")); raw != "" {
		l.ProjectOverrides = map[string]int{}
		for _, part := range strings.Split(raw, ",") {
			id, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			n, convErr := strconv.Atoi(strings.TrimSpace(val))
			if !ok || strings.TrimSpace(id) == "" || convErr != nil || n < 0 {
				return l, fmt.Errorf("invalid AO_PROJECT_WORKER_CAPS entry %q: want project=non-negative-integer", part)
			}
			l.ProjectOverrides[strings.TrimSpace(id)] = n
		}
	}
	pause, err := nonNegativeIntEnv("AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB")
	if err != nil {
		return l, err
	}
	resume, err := nonNegativeIntEnv("AO_ADMISSION_RESUME_AVAILABLE_MEMORY_MB")
	if err != nil {
		return l, err
	}
	l.MemoryPauseBytes = uint64(pause) << 20   //nolint:gosec // validated non-negative above
	l.MemoryResumeBytes = uint64(resume) << 20 //nolint:gosec // validated non-negative above
	if l.MemoryResumeBytes != 0 && l.MemoryResumeBytes <= l.MemoryPauseBytes {
		return l, fmt.Errorf("AO_ADMISSION_RESUME_AVAILABLE_MEMORY_MB must be greater than AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB")
	}
	return l, nil
}

func nonNegativeIntEnv(name string) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid %s %q: want a non-negative integer (0 = unlimited)", name, raw)
	}
	return n, nil
}
