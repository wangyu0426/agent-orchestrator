package persistenthost

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestACPPromptStallTimeoutFromEnv(t *testing.T) {
	previous, wasSet := os.LookupEnv(ACPPromptStallTimeoutEnv)
	if err := os.Unsetenv(ACPPromptStallTimeoutEnv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if wasSet {
			_ = os.Setenv(ACPPromptStallTimeoutEnv, previous)
		} else {
			_ = os.Unsetenv(ACPPromptStallTimeoutEnv)
		}
	})
	got, err := ACPPromptStallTimeoutFromEnv()
	if err != nil || got != DefaultACPPromptStallTimeout {
		t.Fatalf("unset timeout = %s, %v; want %s, nil", got, err, DefaultACPPromptStallTimeout)
	}

	tests := []struct {
		name      string
		value     string
		want      time.Duration
		wantError bool
	}{
		{name: "valid override", value: "60m", want: time.Hour},
		{name: "empty value", value: "", want: DefaultACPPromptStallTimeout, wantError: true},
		{name: "invalid value", value: "soon", want: DefaultACPPromptStallTimeout, wantError: true},
		{name: "zero", value: "0s", want: DefaultACPPromptStallTimeout, wantError: true},
		{name: "negative", value: "-5m", want: DefaultACPPromptStallTimeout, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(ACPPromptStallTimeoutEnv, tt.value)
			got, err := ACPPromptStallTimeoutFromEnv()
			if got != tt.want {
				t.Fatalf("timeout = %s, want %s", got, tt.want)
			}
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, want error %v", err, tt.wantError)
			}
			if err != nil && (!strings.Contains(err.Error(), ACPPromptStallTimeoutEnv) ||
				!strings.Contains(err.Error(), "30m")) {
				t.Fatalf("error = %q, want an actionable setting and duration hint", err)
			}
		})
	}
}
