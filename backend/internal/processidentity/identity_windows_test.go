//go:build windows

package processidentity

import "testing"

func TestCurrentBootIDIsAvailableAndStable(t *testing.T) {
	first, err := currentBootID()
	if err != nil {
		t.Fatalf("currentBootID: %v", err)
	}
	if first == "" {
		t.Fatal("currentBootID returned an empty identifier")
	}
	second, err := currentBootID()
	if err != nil {
		t.Fatalf("second currentBootID: %v", err)
	}
	if second != first {
		t.Fatalf("currentBootID changed within one boot: first=%q second=%q", first, second)
	}
}
