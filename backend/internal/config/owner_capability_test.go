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

func TestReviewPolicyOwnerTokenReadsAndValidatesEnvironment(t *testing.T) {
	t.Setenv(ReviewPolicyOwnerTokenEnv, "")
	if token, err := ReviewPolicyOwnerToken(); err != nil || token != "" {
		t.Fatalf("unset token = %q, err=%v", token, err)
	}
	valid := strings.Repeat("p", 32)
	t.Setenv(ReviewPolicyOwnerTokenEnv, valid)
	if token, err := ReviewPolicyOwnerToken(); err != nil || token != valid {
		t.Fatalf("valid token = %q, err=%v", token, err)
	}
	for _, invalid := range []string{"short", strings.Repeat("x", 4097), strings.Repeat("x", 31) + "\n"} {
		t.Setenv(ReviewPolicyOwnerTokenEnv, invalid)
		if _, err := ReviewPolicyOwnerToken(); err == nil {
			t.Errorf("token %q should be rejected", invalid)
		}
	}
}
