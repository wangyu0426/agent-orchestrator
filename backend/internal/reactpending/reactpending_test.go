package reactpending

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestSignatureLengthPrefixed(t *testing.T) {
	if Signature("ab", "c") == Signature("a", "bc") {
		t.Fatal("field boundary collision")
	}
}

func TestCheckHeadsStale(t *testing.T) {
	cases := []struct {
		head   string
		checks []string
		want   bool
	}{
		{"h2", []string{"h1"}, true},
		{"h2", []string{"h1", "h2"}, false},
		{"h2", nil, false},
		{"", []string{"h1"}, false},
	}
	for _, c := range cases {
		if got := CheckHeadsStale(c.head, c.checks); got != c.want {
			t.Errorf("CheckHeadsStale(%q,%v)=%v", c.head, c.checks, got)
		}
	}
}

func TestMergeBlockersKeepsUnknownAndOrder(t *testing.T) {
	got := MergeBlockers([]string{"unknown:x", "ci"}, []string{"ci", "", "page"})
	if !reflect.DeepEqual(got, []string{"unknown:x", "ci", "page"}) {
		t.Fatalf("got %v", got)
	}
}

func TestIntentValidate(t *testing.T) {
	ok := Intent{PRURL: "u", Signature: "s", ObservedAt: time.Now()}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Intent{{Signature: "s", ObservedAt: time.Now()}, {PRURL: "u", ObservedAt: time.Now()}, {PRURL: "u", Signature: "s"}} {
		if !errors.Is(bad.Validate(), ErrInvalidIntent) {
			t.Fatalf("%+v accepted", bad)
		}
	}
}
