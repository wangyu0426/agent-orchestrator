package config

import (
	"strings"
	"testing"
)

func TestAutoReviewRoundOwnerTokenReadsAndValidatesEnvironment(t *testing.T) {
	t.Setenv(AutoReviewRoundOwnerTokenEnv, "")
	if token, err := AutoReviewRoundOwnerToken(); err != nil || token != "" {
		t.Fatalf("unset token = %q, %v; want empty token", token, err)
	}

	const token = "test-review-round-owner-capability-123456"
	t.Setenv(AutoReviewRoundOwnerTokenEnv, token)
	if got, err := AutoReviewRoundOwnerToken(); err != nil || got != token {
		t.Fatalf("environment token = %q, %v; want configured token", got, err)
	}

	for _, invalid := range []string{"short", strings.Repeat("x", 4097), "token has space"} {
		t.Setenv(AutoReviewRoundOwnerTokenEnv, invalid)
		if _, err := AutoReviewRoundOwnerToken(); err == nil {
			t.Fatalf("invalid token %q was accepted", invalid)
		}
	}
}
