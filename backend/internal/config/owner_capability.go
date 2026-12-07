package config

import (
	"errors"
	"os"
	"strings"
)

// AutoReviewRoundOwnerTokenEnv configures the operator capability used to
// authorize per-PR automatic review round overrides.
const AutoReviewRoundOwnerTokenEnv = "AO_AUTO_REVIEW_ROUND_OWNER_TOKEN" // #nosec G101 -- this names an environment variable; it is not a credential value.

// AutoReviewRoundOwnerToken reads and validates the operator capability. The
// daemon retains only its digest and scrubs the environment value before
// launching managed workers.
func AutoReviewRoundOwnerToken() (string, error) {
	token := strings.TrimSpace(os.Getenv(AutoReviewRoundOwnerTokenEnv))
	if token == "" {
		return "", nil
	}
	if len(token) < 32 || len(token) > 4096 || strings.ContainsFunc(token, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", errors.New("automatic review round owner capability must contain 32 to 4096 printable ASCII characters without whitespace")
	}
	return token, nil
}
