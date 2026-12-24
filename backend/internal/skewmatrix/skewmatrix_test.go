package skewmatrix

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func rel(name string, gen int, legacy bool, schema, eff, plan int) Release {
	return Release{Name: name, Digest: "sha256:" + name, Platform: "linux-amd64", Generation: gen, Legacy: legacy,
		Reader: Reader{SchemaMax: schema, EffectMax: eff, PlanFormatMax: plan},
		Emits:  Emits{Schema: schema, Effect: eff, PlanFormat: plan}}
}

func releases() []Release {
	return []Release{
		rel("n", 3, false, 30, 2, 2),
		rel("n1", 2, false, 20, 1, 1),
		rel("n2", 1, false, 10, 1, 1),
		rel("old", 0+1, true, 10, 1, 1),
	}
}

func cell(t *testing.T, m Matrix, s Scenario, a, b string) Cell {
	t.Helper()
	for _, c := range m.Cells {
		if c.Scenario == s && c.Actor == "sha256:"+a && c.Peer == "sha256:"+b {
			return c
		}
	}
	t.Fatalf("no cell %s %s->%s", s, a, b)
	return Cell{}
}

func build(t *testing.T) Matrix {
	t.Helper()
	rs := releases()
	rs[3] = rel("old", 1, false, 10, 1, 1) // plain N-2, not legacy
	rs = rs[:3]
	m, err := Build(rs, []string{"linux-amd64"})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAdjacentBothDirectionsAndN2Rejected(t *testing.T) {
	m := build(t)
	for _, s := range Scenarios() {
		if isData(s) {
			continue
		}
		if cell(t, m, s, "n", "n1").Expected != Accepted || cell(t, m, s, "n1", "n").Expected != Accepted {
			t.Fatalf("%s: adjacent must pass both ways", s)
		}
		if cell(t, m, s, "n", "n2").Expected != Rejected || cell(t, m, s, "n2", "n").Expected != Rejected {
			t.Fatalf("%s: N-2 must be rejected", s)
		}
	}
}

func TestLegacyCohortOnlyWhenExplicit(t *testing.T) {
	rs := []Release{rel("n", 3, false, 30, 2, 2), rel("old", 1, true, 30, 2, 2)}
	m, err := Build(rs, []string{"linux-amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if cell(t, m, ScenarioCLI, "n", "old").Expected != Accepted {
		t.Fatal("retained legacy cohort must be accepted")
	}
	rs[1].Legacy = false
	m, _ = Build(rs, []string{"linux-amd64"})
	if cell(t, m, ScenarioCLI, "n", "old").Expected != Rejected {
		t.Fatal("unretained old release must be rejected")
	}
}

func TestUnsafeDowngradeRefused(t *testing.T) {
	m := build(t)
	c := cell(t, m, ScenarioPendingRecords, "n", "n1")
	if c.Expected != Rejected || !strings.Contains(c.Reason, "unsafe downgrade") {
		t.Fatalf("N data read by N-1 lacking schema must be refused: %+v", c)
	}
	// Upgrade direction is fine.
	if cell(t, m, ScenarioBackupRestore, "n1", "n").Expected != Accepted {
		t.Fatal("older data read by newer must pass")
	}
	// A reader that declares it can honor everything may take a downgrade.
	rs := []Release{rel("n", 3, false, 30, 2, 2), rel("n1", 2, false, 30, 2, 2)}
	m2, _ := Build(rs, []string{"linux-amd64"})
	if cell(t, m2, ScenarioBackfill, "n", "n1").Expected != Accepted {
		t.Fatal("capable reader should accept")
	}
}

func TestUnknownReaderRefusesDowngrade(t *testing.T) {
	rs := []Release{rel("n", 3, false, 30, 2, 2), rel("n1", 2, false, 0, 0, 0)}
	m, _ := Build(rs, []string{"linux-amd64"})
	c := cell(t, m, ScenarioPendingRecords, "n", "n1")
	if c.Expected != Rejected || !strings.Contains(c.Reason, "unknown") {
		t.Fatalf("unknown capability must refuse: %+v", c)
	}
}

func TestBuildValidation(t *testing.T) {
	ok := []Release{rel("n", 3, false, 1, 1, 1)}
	cases := map[string]struct {
		rs []Release
		p  []string
	}{
		"no platforms":        {ok, nil},
		"no releases":         {nil, []string{"linux-amd64"}},
		"platform no release": {ok, []string{"linux-amd64", "darwin-arm64"}},
		"unclaimed platform":  {append(append([]Release{}, ok...), Release{Digest: "x", Platform: "windows-amd64", Generation: 1}), []string{"linux-amd64"}},
		"duplicate digest":    {append(append([]Release{}, ok...), ok...), []string{"linux-amd64"}},
		"no generation":       {[]Release{{Digest: "x", Platform: "linux-amd64"}}, []string{"linux-amd64"}},
		"duplicate platform":  {ok, []string{"linux-amd64", "linux-amd64"}},
	}
	for name, c := range cases {
		if _, err := Build(c.rs, c.p); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestEveryClaimedPlatformHasCells(t *testing.T) {
	rs := []Release{rel("n", 3, false, 1, 1, 1), rel("n1", 2, false, 1, 1, 1)}
	for _, r := range append([]Release{}, rs...) {
		r.Platform, r.Digest = "darwin-arm64", r.Digest+"-d"
		rs = append(rs, r)
	}
	m, err := Build(rs, []string{"linux-amd64", "darwin-arm64"})
	if err != nil {
		t.Fatal(err)
	}
	per := map[string]int{}
	for _, c := range m.Cells {
		per[c.Platform]++
	}
	if per["linux-amd64"] != 2*len(Scenarios()) || per["darwin-arm64"] != 2*len(Scenarios()) {
		t.Fatalf("cells per platform: %v", per)
	}
}

func recordAll(m Matrix) []Record {
	var out []Record
	for _, c := range m.Cells {
		out = append(out, Record{CellID: c.ID(), Result: c.Expected, Evidence: "ev:" + c.ID()})
	}
	return out
}

func TestEvaluate(t *testing.T) {
	m := build(t)
	recs := recordAll(m)
	if !Evaluate(m, recs).Clean() {
		t.Fatal("full records must be clean")
	}
	if r := Evaluate(m, recs[1:]); len(r.Missing) != 1 {
		t.Fatalf("missing: %+v", r)
	}
	bad := append([]Record(nil), recs...)
	if bad[0].Result == Accepted {
		bad[0].Result = Rejected
	} else {
		bad[0].Result = Accepted
	}
	if r := Evaluate(m, bad); len(r.Mismatched) != 1 {
		t.Fatalf("mismatch: %+v", r)
	}
	noEv := append([]Record(nil), recs...)
	noEv[0].Evidence = ""
	if r := Evaluate(m, noEv); len(r.Missing) != 1 {
		t.Fatalf("evidence-less record must not count: %+v", r)
	}
	extra := append(append([]Record(nil), recs...), Record{CellID: "nope", Result: Accepted, Evidence: "e"}, recs[0])
	if r := Evaluate(m, extra); len(r.Unexpected) != 1 || len(r.Duplicate) != 1 {
		t.Fatalf("extra: %+v", r)
	}
}

func TestCertifyPreservesLastAndRejectsMismatch(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if c, err := s.Load(); c != nil || err != nil {
		t.Fatalf("empty store: %v %v", c, err)
	}
	m := build(t)
	if err := s.Certify(m, recordAll(m), m.Digest); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load()
	if err != nil || got.Matrix.Digest != m.Digest {
		t.Fatalf("load: %v %v", got, err)
	}

	// A different candidate against the old pin is rejected.
	other, _ := Build([]Release{rel("n", 3, false, 30, 2, 2), rel("n1", 2, false, 20, 1, 1), rel("z", 3, false, 1, 1, 1)}, []string{"linux-amd64"})
	if err := s.Certify(other, recordAll(other), m.Digest); !errors.Is(err, ErrMismatchedCandidate) {
		t.Fatalf("mismatch: %v", err)
	}
	if err := s.Certify(other, recordAll(other), ""); !errors.Is(err, ErrMismatchedCandidate) {
		t.Fatalf("no pin: %v", err)
	}
	// Right pin, incomplete records: not certified.
	if err := s.Certify(other, nil, other.Digest); !errors.Is(err, ErrNotCertified) {
		t.Fatalf("incomplete: %v", err)
	}
	// A tampered candidate whose digest field was edited is rejected.
	forged := other
	forged.Cells = append([]Cell(nil), other.Cells...)
	forged.Cells[0].Expected = Rejected + "x"
	if err := s.Certify(forged, recordAll(forged), forged.Digest); !errors.Is(err, ErrMismatchedCandidate) {
		t.Fatalf("forged: %v", err)
	}
	got, err = s.Load()
	if err != nil || got.Matrix.Digest != m.Digest {
		t.Fatalf("last certified must be preserved: %v %v", got, err)
	}
}

func TestLoadRejectsTamperedFile(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	m := build(t)
	if err := s.Certify(m, recordAll(m), m.Digest); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(s.path())
	b = []byte(strings.Replace(string(b), `"accepted"`, `"rejected"`, 1))
	if err := os.WriteFile(s.path(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered: %v", err)
	}
	if err := os.WriteFile(s.path(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestWriterEmitsNotReadMaxDecidesDowngrade(t *testing.T) {
	// Newer release reads high but still writes what N-1 can honor.
	w := rel("n", 3, false, 30, 2, 2)
	w.Emits = Emits{Schema: 20, Effect: 1, PlanFormat: 1}
	r := rel("n1", 2, false, 20, 1, 1)
	if ok, why := CanReadDowngrade(w, r); !ok {
		t.Fatalf("emitting old versions must pass: %s", why)
	}
	// Writer that emits above its own read max is still caught.
	w.Emits.Schema = 40
	if ok, _ := CanReadDowngrade(w, r); ok {
		t.Fatal("emitting newer schema must be refused")
	}
	w.Emits = Emits{}
	if ok, why := CanReadDowngrade(w, r); ok || !strings.Contains(why, "unknown") {
		t.Fatalf("unknown emitted versions must refuse: %v %s", ok, why)
	}
}

func TestScenarioListCannotBeShrunk(t *testing.T) {
	s := Scenarios()
	s[0] = "x"
	if Scenarios()[0] == "x" {
		t.Fatal("Scenarios must return a copy")
	}
}

func TestStrippedMatrixRejected(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	m := build(t)
	stripped := m
	stripped.Cells = nil
	stripped.Digest = digest(stripped)
	if err := st.Certify(stripped, nil, stripped.Digest); !errors.Is(err, ErrMismatchedCandidate) {
		t.Fatalf("stripped cells: %v", err)
	}
}

func TestPlatformEditChangesDigestAndLoadRejects(t *testing.T) {
	m := build(t)
	edited := m
	edited.Platforms = append([]string{"darwin-arm64"}, m.Platforms...)
	if digest(edited) == m.Digest {
		t.Fatal("platforms must be in the digest")
	}
	st := Store{Dir: t.TempDir()}
	if err := st.Certify(m, recordAll(m), m.Digest); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(st.path())
	b = []byte(strings.Replace(string(b), `"Platforms":["linux-amd64"]`, `"Platforms":["linux-amd64","darwin-arm64"]`, 1))
	if err := os.WriteFile(st.path(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("platform edit: %v", err)
	}
}
