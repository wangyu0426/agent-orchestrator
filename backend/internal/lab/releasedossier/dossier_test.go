package releasedossier

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/soakqual"
)

func goodRun(tuple string) soakqual.Run {
	g := soakqual.DefaultGates()
	samples := []float64{1, 1, 1, 1, 1, 1}
	ms := time.Millisecond
	return soakqual.Run{
		Tuple: tuple, Advertised: true,
		Cycles: g.Cycles, Elapsed: g.Soak, Replacements: g.Replacements,
		Outages: []time.Duration{ms}, Adoptions: []time.Duration{ms}, Latencies: []time.Duration{ms},
		PeakRSS: 100, SecondCycleRequests: 10, TotalRequests: 100,
		Pending: soakqual.Pending{Expected: 3, Accounted: 3},
		Trends:  []soakqual.Trend{{Name: "orphans", Samples: samples}, {Name: "queue_depth", Samples: samples}},
		Injections: []soakqual.InjectionRecord{
			{Injection: soakqual.ProviderLoss, Outcome: soakqual.Handled},
			{Injection: soakqual.SilentLongTool, Outcome: soakqual.Handled},
			{Injection: soakqual.PartialObservation, Outcome: soakqual.Handled},
			{Injection: soakqual.UnrelatedRestart, Outcome: soakqual.Handled},
		},
	}
}

func packet(t *testing.T, tuples ...string) soakqual.Packet {
	t.Helper()
	var runs []soakqual.Run
	for _, tu := range tuples {
		runs = append(runs, goodRun(tu))
	}
	p, err := soakqual.Evaluate(soakqual.Input{
		Campaign: "c1", Fixture: "fx", Artifacts: []string{"sha-daemon", "sha-host"},
		Gates: soakqual.DefaultGates(), Baseline: soakqual.Baseline{LatencyP95: time.Second, PeakRSS: 1000},
		Runs: runs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func fixture(t *testing.T) (Input, Trusted) {
	t.Helper()
	in := Input{
		ID: "rel-1", Revision: "rev-1", Scope: []string{"codex-chat", "agy-acp"},
		Artifacts: []Artifact{
			{Unit: "daemon", Digest: "sha-daemon", Signature: "sig-d"},
			{Unit: "host", Digest: "sha-host", Signature: "sig-h"},
		},
		Packet: packet(t, "codex-chat", "agy-acp"),
		Gates:  []Gate{{Name: "soak", Passed: true, Evidence: "e1"}, {Name: "crash", Passed: true, Evidence: "e2"}},
		Risks:  []Risk{{ID: "r1", Description: "pty path excluded"}},
		Drill:  Drill{Performed: true, Passed: true, Evidence: "drill-1"},
	}
	tr := Trusted{
		Revision:   "rev-1",
		Signatures: map[string]string{"daemon": "sig-d", "host": "sig-h"},
		Drill:      Drill{Performed: true, Passed: true, Evidence: "drill-1"},
		Artifacts:  map[string]string{"daemon": "sha-daemon", "host": "sha-host"},
		Gates:      map[string]Gate{"soak": {Passed: true, Evidence: "e1"}, "crash": {Passed: true, Evidence: "e2"}},
		Owners:     map[string]string{"att-1": "owner"},
		Exceptions: map[string]string{"x1": "owner-note-1"},
	}
	tr.PacketDigest = in.Packet.Digest
	return in, tr
}

func build(t *testing.T, mut func(*Input, *Trusted)) (Dossier, Trusted) {
	t.Helper()
	in, tr := fixture(t)
	if mut != nil {
		mut(&in, &tr)
	}
	d, err := Build(in, tr)
	if err != nil {
		t.Fatal(err)
	}
	return d, tr
}

func hasBlocker(d Dossier, sub string) bool {
	for _, b := range d.Blockers {
		if strings.Contains(b, sub) {
			return true
		}
	}
	return false
}

func TestCleanDossierIsReadyButApprovesNothing(t *testing.T) {
	d, _ := build(t, nil)
	if !d.Ready() || !d.Verify() {
		t.Fatalf("want ready verified dossier, blockers=%v", d.Blockers)
	}
	s := Store{Dir: t.TempDir()}
	if err := s.SaveDossier(d); err != nil {
		t.Fatal(err)
	}
	if cur, err := s.Current(); err != nil || cur != nil {
		t.Fatalf("a dossier alone must not approve anything: %v %v", cur, err)
	}
}

func TestBlockers(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Input, *Trusted)
		want string
	}{
		{"changed revision", func(in *Input, _ *Trusted) { in.Revision = "rev-2" }, "revision"},
		{"empty trusted revision", func(_ *Input, tr *Trusted) { tr.Revision = "" }, "revision"},
		{"digest differs", func(in *Input, _ *Trusted) { in.Artifacts[0].Digest = "other" }, "digest differs"},
		{"missing signature", func(in *Input, _ *Trusted) { in.Artifacts[1].Signature = "" }, "no trusted verified signature"},
		{"missing artifact", func(in *Input, _ *Trusted) { in.Artifacts = in.Artifacts[:1] }, "missing from the dossier"},
		{"untrusted artifact", func(_ *Input, tr *Trusted) { delete(tr.Artifacts, "host") }, "not in the trusted set"},
		{"packet tested other build", func(in *Input, _ *Trusted) { in.Artifacts[0].Digest = "sha-x" }, "artifact set differs"},
		{"tampered packet", func(in *Input, _ *Trusted) {
			in.Packet.Verdicts[0].Status = soakqual.Supported
			in.Packet.Campaign = "x"
		}, "fails its digest"},
		{"scope not supported", func(in *Input, _ *Trusted) { in.Scope = append(in.Scope, "native-pty") }, "not Supported"},
		{"failed gate", func(in *Input, _ *Trusted) { in.Gates[0].Passed = false }, "failed or has no evidence"},
		{"gate without evidence", func(in *Input, _ *Trusted) { in.Gates[1].Evidence = "" }, "no evidence"},
		{"missing required gate", func(in *Input, _ *Trusted) { in.Gates = in.Gates[:1] }, "no recorded result"},
		{"unapproved exception", func(in *Input, _ *Trusted) { in.Exceptions = []Exception{{ID: "x1"}} }, "no trusted human approval"},
		{"forged exception approval", func(in *Input, _ *Trusted) { in.Exceptions = []Exception{{ID: "x1", ApprovalRef: "forged"}} }, "no trusted human approval"},
		{"duplicate packet digest hides omitted artifact", func(in *Input, _ *Trusted) {
			in.Packet.Artifacts = []string{"sha-daemon", "sha-daemon"}
			in.Packet.Digest = ""
		}, "artifact set differs"},
		{"drill missing", func(in *Input, _ *Trusted) { in.Drill = Drill{} }, "drill"},
		{"invented packet", func(in *Input, _ *Trusted) {
			in.Packet = packet(t, "codex-chat", "agy-acp", "native-pty")
			in.Scope = append(in.Scope, "native-pty")
		}, "not the trusted recorded packet"},
		{"forged signature", func(in *Input, _ *Trusted) { in.Artifacts[0].Signature = "forged" }, "no trusted verified signature"},
		{"forged gate evidence", func(in *Input, _ *Trusted) { in.Gates[0].Evidence = "fabricated" }, "trusted passing record"},
		{"forged drill evidence", func(in *Input, _ *Trusted) { in.Drill.Evidence = "fabricated" }, "drill"},
		{"trusted gate failed", func(_ *Input, tr *Trusted) { tr.Gates["soak"] = Gate{Passed: false, Evidence: "e1"} }, "trusted passing record"},
		{"trusted drill failed", func(_ *Input, tr *Trusted) { tr.Drill.Passed = false }, "drill"},
		{"trusted drill absent", func(_ *Input, tr *Trusted) { tr.Drill = Drill{} }, "drill"},
		{"drill failed", func(in *Input, _ *Trusted) { in.Drill.Passed = false }, "drill"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, _ := build(t, c.mut)
			if d.Ready() || !hasBlocker(d, c.want) {
				t.Fatalf("want blocker %q, got %v", c.want, d.Blockers)
			}
		})
	}
}

func TestApprovedExceptionDoesNotBlock(t *testing.T) {
	d, _ := build(t, func(in *Input, _ *Trusted) {
		in.Exceptions = []Exception{{ID: "x1", ApprovalRef: "owner-note-1"}}
	})
	if !d.Ready() {
		t.Fatal(d.Blockers)
	}
}

func saved(t *testing.T, mut func(*Input, *Trusted)) (Store, Dossier, Trusted) {
	t.Helper()
	d, tr := build(t, mut)
	s := Store{Dir: t.TempDir()}
	if err := s.SaveDossier(d); err != nil {
		t.Fatal(err)
	}
	return s, d, tr
}

func rec(d Dossier, dec Decision, scope ...string) Record {
	var arts []string
	for _, a := range d.Artifacts {
		arts = append(arts, a.Digest)
	}
	return Record{DossierID: d.ID, Dossier: d.Digest, Decision: dec, Owner: "owner",
		Attestation: "att-1", Artifacts: arts, Scope: scope, Reason: "because"}
}

func TestAcceptRecordsExactSet(t *testing.T) {
	s, d, tr := saved(t, nil)
	if err := s.Decide(rec(d, Accept, d.Scope...), tr); err != nil {
		t.Fatal(err)
	}
	cur, err := s.Current()
	if err != nil || cur == nil || cur.Dossier != d.Digest || len(cur.Scope) != 2 {
		t.Fatalf("%+v %v", cur, err)
	}
	other := rec(d, Accept, d.Scope...)
	other.Reason = "other"
	if err := s.Decide(other, tr); !errors.Is(err, ErrExists) {
		t.Fatalf("a different second decision must be refused, got %v", err)
	}
}

func TestAcceptRefusals(t *testing.T) {
	t.Run("unready dossier", func(t *testing.T) {
		s, d, tr := saved(t, func(in *Input, _ *Trusted) { in.Artifacts[0].Signature = "" })
		if err := s.Decide(rec(d, Accept, d.Scope...), tr); !errors.Is(err, ErrNotAcceptable) {
			t.Fatal(err)
		}
		if c, _ := s.Current(); c != nil {
			t.Fatal("approved set must stay empty")
		}
	})
	t.Run("not an owner", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		r := rec(d, Accept, d.Scope...)
		r.Owner = "merge-bot"
		if err := s.Decide(r, tr); !errors.Is(err, ErrNotOwner) {
			t.Fatal(err)
		}
	})
	t.Run("no attestation", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		r := rec(d, Accept, d.Scope...)
		r.Attestation = ""
		if err := s.Decide(r, tr); !errors.Is(err, ErrNotOwner) {
			t.Fatal(err)
		}
	})
	t.Run("changed input requires requalification", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		tr.Revision = "rev-2"
		if err := s.Decide(rec(d, Accept, d.Scope...), tr); !errors.Is(err, ErrRequalify) {
			t.Fatal(err)
		}
	})
	t.Run("rebuilt dossier digest", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		r := rec(d, Accept, d.Scope...)
		r.Dossier = "stale"
		if err := s.Decide(r, tr); !errors.Is(err, ErrRequalify) {
			t.Fatal(err)
		}
	})
	t.Run("wrong artifact set", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		r := rec(d, Accept, d.Scope...)
		r.Artifacts = r.Artifacts[:1]
		if err := s.Decide(r, tr); !errors.Is(err, ErrScope) {
			t.Fatal(err)
		}
	})
	t.Run("accept must be exact scope", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		if err := s.Decide(rec(d, Accept, "codex-chat"), tr); !errors.Is(err, ErrScope) {
			t.Fatal(err)
		}
	})
	t.Run("unknown decision", func(t *testing.T) {
		s, d, tr := saved(t, nil)
		if err := s.Decide(rec(d, "approve", d.Scope...), tr); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	})
}

func TestNarrow(t *testing.T) {
	s, d, tr := saved(t, nil)
	if err := s.Decide(rec(d, Narrow, "codex-chat", "agy-acp"), tr); !errors.Is(err, ErrScope) {
		t.Fatalf("narrow to the full scope must be refused: %v", err)
	}
	if err := s.Decide(rec(d, Narrow, "native-pty"), tr); !errors.Is(err, ErrScope) {
		t.Fatalf("narrow cannot add scope: %v", err)
	}
	if err := s.Decide(rec(d, Narrow, "agy-acp"), tr); err != nil {
		t.Fatal(err)
	}
	if cur, _ := s.Current(); cur == nil || len(cur.Scope) != 1 || cur.Scope[0] != "agy-acp" || cur.Decision != Narrow {
		t.Fatalf("%+v", cur)
	}
}

func TestRejectAndDeferRetainPreviousSet(t *testing.T) {
	s, d1, tr := saved(t, nil)
	if err := s.Decide(rec(d1, Accept, d1.Scope...), tr); err != nil {
		t.Fatal(err)
	}
	for i, dec := range []Decision{Reject, Defer} {
		in, tr2 := fixture(t)
		in.ID = "rel-" + string(rune('2'+i))
		in.Revision = "rev-2"
		tr2.Revision = "rev-2"
		d, err := Build(in, tr2)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SaveDossier(d); err != nil {
			t.Fatal(err)
		}
		r := rec(d, dec, d.Scope...)
		if err := s.Decide(r, tr2); err != nil {
			t.Fatal(err)
		}
		cur, _ := s.Current()
		if cur == nil || cur.Dossier != d1.Digest {
			t.Fatalf("%s must retain the previous approved set, got %+v", dec, cur)
		}
	}
}

func TestRejectRequiresReason(t *testing.T) {
	s, d, tr := saved(t, nil)
	r := rec(d, Reject)
	r.Reason = ""
	if err := s.Decide(r, tr); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestNewAcceptRetainsPrevious(t *testing.T) {
	s, d1, tr := saved(t, nil)
	if err := s.Decide(rec(d1, Accept, d1.Scope...), tr); err != nil {
		t.Fatal(err)
	}
	in, tr2 := fixture(t)
	in.ID = "rel-2"
	d2, _ := Build(in, tr2)
	if err := s.SaveDossier(d2); err != nil {
		t.Fatal(err)
	}
	if err := s.Decide(rec(d2, Accept, d2.Scope...), tr2); err != nil {
		t.Fatal(err)
	}
	prev, err := s.Previous()
	if err != nil || len(prev) != 1 || prev[0].Dossier != d1.Digest {
		t.Fatalf("%+v %v", prev, err)
	}
}

func TestStoreImmutableAndCorruption(t *testing.T) {
	s, d, tr := saved(t, nil)
	if err := s.SaveDossier(d); !errors.Is(err, ErrExists) {
		t.Fatalf("dossier must be immutable: %v", err)
	}
	bad := d
	bad.Revision = "forged"
	if err := (Store{Dir: t.TempDir()}).SaveDossier(bad); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered dossier must not save: %v", err)
	}
	if _, err := s.LoadDossier("../x"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := s.Decide(rec(d, Accept, d.Scope...), tr); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(s.approvedPath(), `{"Current":null}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Current(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered approved set must be corrupt: %v", err)
	}
}

func TestBuildRejectsEmpty(t *testing.T) {
	in, tr := fixture(t)
	in.Scope = nil
	if _, err := Build(in, tr); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o600) }

func TestDecideResumesAfterApplyFailure(t *testing.T) {
	s, d, tr := saved(t, nil)
	r := rec(d, Accept, d.Scope...)
	// Break the approved-set path so applying fails after the decision is written.
	if err := os.Mkdir(s.approvedPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Decide(r, tr); err == nil {
		t.Fatal("expected apply failure")
	}
	if err := os.Remove(s.approvedPath()); err != nil {
		t.Fatal(err)
	}
	if err := s.Decide(r, tr); err != nil {
		t.Fatalf("identical retry must resume: %v", err)
	}
	if cur, _ := s.Current(); cur == nil || cur.Dossier != d.Digest {
		t.Fatalf("%+v", cur)
	}
	if err := s.Decide(r, tr); err != nil {
		t.Fatalf("applied retry is idempotent: %v", err)
	}
	other := r
	other.Reason = "different"
	if err := s.Decide(other, tr); !errors.Is(err, ErrExists) {
		t.Fatalf("a different record must be refused: %v", err)
	}
}

func TestForgedAttestationRefused(t *testing.T) {
	s, d, tr := saved(t, nil)
	r := rec(d, Accept, d.Scope...)
	r.Attestation = "made-up"
	if err := s.Decide(r, tr); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("unknown attestation: %v", err)
	}
	r = rec(d, Accept, d.Scope...)
	tr.Owners = map[string]string{"att-1": "someone-else"}
	if err := s.Decide(r, tr); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("attestation bound to another identity: %v", err)
	}
}
