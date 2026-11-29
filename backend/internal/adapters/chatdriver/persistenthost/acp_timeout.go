package persistenthost

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	// ACPPromptStallTimeoutEnv configures the maximum quiet period for an ACP
	// prompt before the persistent host cancels and settles it.
	ACPPromptStallTimeoutEnv = "AO_ACP_PROMPT_STALL_TIMEOUT"

	// DefaultACPPromptStallTimeout is the quiet period used when no valid
	// override is configured.
	DefaultACPPromptStallTimeout = 30 * time.Minute
)

// ACPPromptStallTimeoutFromEnv resolves the prompt timeout in the process that
// owns the ACP relay. Invalid values fall back to the default and return an
// actionable warning error for the caller to log.
func ACPPromptStallTimeoutFromEnv() (time.Duration, error) {
	raw, ok := os.LookupEnv(ACPPromptStallTimeoutEnv)
	if !ok {
		return DefaultACPPromptStallTimeout, nil
	}
	return parseACPPromptStallTimeout(raw)
}

func parseACPPromptStallTimeout(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	duration, err := time.ParseDuration(raw)
	if err != nil {
		return DefaultACPPromptStallTimeout, fmt.Errorf(
			"invalid %s %q: use a positive Go duration such as 30m; using the default %s: %w",
			ACPPromptStallTimeoutEnv, raw, DefaultACPPromptStallTimeout, err,
		)
	}
	if duration <= 0 {
		return DefaultACPPromptStallTimeout, fmt.Errorf(
			"invalid %s %q: value must be positive; use a Go duration such as 30m; using the default %s",
			ACPPromptStallTimeoutEnv, raw, DefaultACPPromptStallTimeout,
		)
	}
	return duration, nil
}
