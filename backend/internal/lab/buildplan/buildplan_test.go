package buildplan

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const (
	baseSHA   = "1111111111111111111111111111111111111111"
	oldSHA    = "2222222222222222222222222222222222222222"
	targetSHA = "3333333333333333333333333333333333333333"
	newerSHA  = "4444444444444444444444444444444444444444"
)

func baseFiles() map[string]string {
	imp := func(p string) string {
		return "package x\n\nimport _ \"" + modulePath + "/" + p + "\"\n"
	}
	return map[string]string{
		"go.work":                                                  "go 1.27\n",
		"backend/go.mod":                                           "module " + modulePath + "\n",
		"backend/main.go":                                          imp("internal/daemonpkg"),
		"backend/cmd/ao/main.go":                                   imp("internal/daemonpkg"),
		"backend/internal/daemonpkg/d.go":                          imp("internal/shared") + "import _ \"" + modulePath + "/internal/skills\"\n" + "import _ \"" + modulePath + "/internal/storage/sqlite\"\n",
		"backend/internal/shared/s.go":                             "package shared\n",
		"backend/internal/storage/sqlite/db.go":                    "package sqlite\n\nimport \"embed\"\n\n//go:embed migrations/*.sql\nvar FS embed.FS\n",
		"backend/internal/storage/sqlite/migrations/001.sql":       "create table a(x);",
		"backend/internal/adapters/chatdriver/persistenthost/h.go": imp("internal/shared"),
		"backend/internal/adapters/runtime/ptyexec/p.go":           "package ptyexec\n",
		"backend/internal/lab/observe/scmjobs/s.go":                "package scmjobs\n",
		"backend/internal/unrelated/u.go":                          "package unrelated\n",
		"backend/internal/skills/skills.go":                        "package skills\n\nimport \"embed\"\n\n//go:embed assets/*.md\nvar FS embed.FS\n",
		"backend/internal/skills/assets/a.md":                      "a",
		"backend/internal/shared/s_test.go":                        "package shared\n",
		"backend/internal/httpd/apispec/openapi.yaml":              "openapi: 3\n",
		"operator-gateway/gateway.py":                              "print(1)\n",
		"frontend/src/a.ts":                                        "export {}\n",
		"docs/x.md":                                                "x\n",
		".github/workflows/build-artifacts.yml":                    "name: b\n",
	}
}

func edited(edits map[string]string) map[string]string {
	f := baseFiles()
	for p, c := range edits {
		if c == "" {
			delete(f, p)
		} else {
			f[p] = c
		}
	}
	return f
}

func dg(s string) string { return fmt.Sprintf("sha256:%064x", []byte(s)) }

var platforms = []string{"linux-x64"}

func art(u Unit, sha, tag string) Artifact {
	return Artifact{
		Unit: u, Platform: "linux-x64", SourceSHA: sha, BuildID: "b-" + tag, Digest: dg(tag),
		CI: "ci/" + tag, Provenance: "prov/" + tag, MinLauncher: 1,
		HostProtocols: []string{"chat/1", "pty/5"}, SchemaRead: Range{1, 5}, SchemaWrite: Range{1, 5},
		PendingRecords: []int{1, 2}, RecoveryTools: []string{"ao-recover"},
	}
}

func inventory() Inventory {
	var es []Artifact
	for _, u := range []Unit{UnitDaemon, UnitCLI, UnitHost, UnitPoller, UnitGateway, UnitDesktop} {
		es = append(es, art(u, baseSHA, "old-"+string(u)))
	}
	return Inventory{
		Entries: es,
		Scopes: []ScopeDecl{
			{Tree: "controller", Unit: UnitDaemon, Scope: "ao-daemon.service", StopExclude: []Unit{UnitHost}},
			{Tree: "host", Unit: UnitHost, Scope: "ao-host.slice"},
			{Tree: "poller", Unit: UnitPoller, Scope: "ao-poller.service"},
			{Tree: "gateway", Unit: UnitGateway, Scope: "ao-gateway.service"},
		},
		Shims:           []Shim{{Name: "pty-v5", Unit: UnitHost, Digest: dg("old-host")}},
		LiveHostDigests: []string{dg("old-host")},
	}
}

func evidence(sha string) Evidence {
	return Evidence{SHA: sha, Green: true, CI: "ci/run1", Provenance: "prov/run1"}
}

func request(target map[string]string) Request {
	return Request{
		TargetSHA: targetSHA, Evidence: evidence(targetSHA), Inventory: inventory(), Platforms: platforms,
		Source: MapSource{baseSHA: baseFiles(), targetSHA: target},
	}
}

func rebuilt(p *Plan) []Unit {
	var out []Unit
	for _, u := range p.Units {
		if u.Action == ActionRebuild {
			out = append(out, u.Unit)
		}
	}
	return out
}

func TestAffectedScopes(t *testing.T) {
	cases := []struct {
		name  string
		edits map[string]string
		want  []Unit
	}{
		{"gateway only", map[string]string{"operator-gateway/gateway.py": "print(2)\n"}, []Unit{UnitGateway}},
		{"host only", map[string]string{"backend/internal/adapters/runtime/ptyexec/p.go": "package ptyexec\n\nvar X = 1\n"}, []Unit{UnitHost}},
		{"poller only", map[string]string{"backend/internal/lab/observe/scmjobs/s.go": "package scmjobs\n\nvar X = 1\n"}, []Unit{UnitPoller}},
		{"shared dependency", map[string]string{"backend/internal/shared/s.go": "package shared\n\nvar X = 1\n"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop, UnitHost}},
		{"embedded migration", map[string]string{"backend/internal/storage/sqlite/migrations/002.sql": "x"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop}},
		{"generated schema", map[string]string{"backend/internal/httpd/apispec/openapi.yaml": "openapi: 4\n"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop}},
		{"frontend only", map[string]string{"frontend/src/a.ts": "export const a = 1\n"}, []Unit{UnitDesktop}},
		{"daemon only", map[string]string{"backend/internal/daemonpkg/d.go": "package d\n"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop}},
		{"docs and tests only", map[string]string{"docs/x.md": "y", "backend/internal/shared/s_test.go": "package shared\n\nvar T = 1\n"}, nil},
		{"embedded markdown", map[string]string{"backend/internal/skills/assets/a.md": "changed"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop}},
		{"unembedded markdown in package", map[string]string{"backend/internal/shared/README.md": "x"}, nil},
		{"unreferenced package", map[string]string{"backend/internal/unrelated/u.go": "package unrelated\n\nvar X = 1\n"}, nil},
		{"toolchain", map[string]string{"backend/go.mod": "module " + modulePath + "\n\ngo 1.27\n"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop, UnitGateway, UnitHost, UnitPoller}},
		{"build workflow", map[string]string{".github/workflows/build-artifacts.yml": "name: c\n"}, []Unit{UnitCLI, UnitDaemon, UnitDesktop, UnitGateway, UnitHost, UnitPoller}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewPlan(request(edited(tc.edits)))
			if err != nil {
				t.Fatal(err)
			}
			if got := rebuilt(p); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("rebuilt %v, want %v", got, tc.want)
			}
			if p.Report.Blocked() {
				t.Fatalf("unexpected blockers: %+v", p.Report)
			}
		})
	}
}

func TestNewImportMakesUnitAffected(t *testing.T) {
	// The poller starts importing shared: both trees' closures are consulted.
	target := edited(map[string]string{
		"backend/internal/lab/observe/scmjobs/s.go": "package scmjobs\n\nimport _ \"" + modulePath + "/internal/shared\"\n",
	})
	p, err := NewPlan(request(target))
	if err != nil {
		t.Fatal(err)
	}
	if got := rebuilt(p); !reflect.DeepEqual(got, []Unit{UnitPoller}) {
		t.Fatalf("got %v", got)
	}
}

func TestUnclassifiedInputHoldsAndExpands(t *testing.T) {
	p, err := NewPlan(request(edited(map[string]string{"scripts/new-tool.sh": "echo"})))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Report.Blocked() || len(rebuilt(p)) != 6 {
		t.Fatalf("want all units rebuilt and blocked, got %v %+v", rebuilt(p), p.Report)
	}
	if _, err := Seal(p, evidence(targetSHA), inventory(), nil, 1); !isCode(err, CodeBlocked) {
		t.Fatalf("seal must refuse a blocked plan: %v", err)
	}
}

func isCode(err error, code Code) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

func TestExplicitOlderRevisionAndRejections(t *testing.T) {
	// An older green revision is selected explicitly; no newer head is consulted.
	req := request(nil)
	req.TargetSHA, req.Evidence = oldSHA, evidence(oldSHA)
	req.Source = MapSource{baseSHA: baseFiles(), oldSHA: edited(map[string]string{"operator-gateway/gateway.py": "print(0)\n"}), newerSHA: edited(nil)}
	p, err := NewPlan(req)
	if err != nil {
		t.Fatal(err)
	}
	if p.TargetSHA != oldSHA || !reflect.DeepEqual(rebuilt(p), []Unit{UnitGateway}) {
		t.Fatalf("plan %+v", p)
	}

	bad := map[string]func(*Request){
		"newer substituted head": func(r *Request) { r.Evidence = evidence(newerSHA) },
		"missing evidence":       func(r *Request) { r.Evidence = Evidence{} },
		"not green":              func(r *Request) { r.Evidence.Green = false },
		"missing provenance":     func(r *Request) { r.Evidence.Provenance = "" },
		"ref instead of sha":     func(r *Request) { r.TargetSHA = "main" },
		"unknown revision":       func(r *Request) { r.TargetSHA = newerSHA; r.Evidence = evidence(newerSHA) },
	}
	want := map[string]Code{
		"newer substituted head": CodeSubstitutedHead, "missing evidence": CodeNoEvidence, "not green": CodeNoEvidence,
		"missing provenance": CodeMissingProvenance, "ref instead of sha": CodeBadTarget, "unknown revision": CodeSource,
	}
	for name, mut := range bad {
		t.Run(name, func(t *testing.T) {
			r := request(edited(nil))
			mut(&r)
			if _, err := NewPlan(r); !isCode(err, want[name]) {
				t.Fatalf("got %v, want %s", err, want[name])
			}
		})
	}
}

func TestScopeBlockers(t *testing.T) {
	cases := map[string]func(*Inventory){
		"shared scope":       func(i *Inventory) { i.Scopes[1].Scope = i.Scopes[0].Scope },
		"stop reaches hosts": func(i *Inventory) { i.Scopes[0].StopExclude = nil },
		"undeclared scope":   func(i *Inventory) { i.Scopes = i.Scopes[:2] },
	}
	want := map[string]string{"shared scope": "shared_scope", "stop reaches hosts": "stop_reaches_hosts", "undeclared scope": "scope_undeclared"}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			r := request(edited(map[string]string{"backend/internal/shared/s.go": "package shared\n\nvar X = 1\n", "operator-gateway/gateway.py": "2"}))
			mut(&r.Inventory)
			p, err := NewPlan(r)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, f := range p.Report.Findings {
				found = found || (f.Code == want[name] && f.Severity == SeverityBlocker)
			}
			if !found {
				t.Fatalf("want %s: %+v", want[name], p.Report)
			}
		})
	}
}

func TestInventoryGapsBlock(t *testing.T) {
	r := request(edited(nil))
	r.Inventory.Entries[0].Provenance = ""
	r.Inventory.Entries[1].Digest = "nope"
	p, err := NewPlan(r)
	if err != nil {
		t.Fatal(err)
	}
	codes := ""
	for _, f := range p.Report.Findings {
		codes += f.Code + " "
	}
	if !strings.Contains(codes, "installed_provenance_missing") || !strings.Contains(codes, "installed_digest_missing") {
		t.Fatalf("codes %s", codes)
	}
}

type fakeTrust map[[3]string]Artifact

func (f fakeTrust) Attest(u Unit, platform, sha string) (Artifact, bool) {
	a, ok := f[[3]string{string(u), platform, sha}]
	return a, ok
}

func trustFor(entries ...[]Artifact) fakeTrust {
	t := fakeTrust{}
	for _, g := range entries {
		for _, e := range g {
			t[[3]string{string(e.Unit), e.Platform, e.SourceSHA}] = e
		}
	}
	return t
}

// sealGateway seals a set where only the gateway is rebuilt.
func sealGateway(t *testing.T) (*ReleaseSet, *Plan, Inventory, fakeTrust, []Artifact) {
	t.Helper()
	r := request(edited(map[string]string{"operator-gateway/gateway.py": "print(2)\n"}))
	p, err := NewPlan(r)
	if err != nil {
		t.Fatal(err)
	}
	builds := []Artifact{art(UnitGateway, targetSHA, "new-gateway")}
	set, err := Seal(p, r.Evidence, r.Inventory, builds, 1)
	if err != nil {
		t.Fatal(err)
	}
	return set, p, r.Inventory, trustFor(builds, r.Inventory.Entries), builds
}

func TestSealVerifyRoundTrip(t *testing.T) {
	set, plan, inv, trust, _ := sealGateway(t)
	if len(set.Entries) != 6 || !set.RollbackAllowed || set.Digest == "" {
		t.Fatalf("set %+v", set)
	}
	if !reflect.DeepEqual(set.Reused, []Unit{UnitCLI, UnitDaemon, UnitDesktop, UnitHost, UnitPoller}) {
		t.Fatalf("reused %v", set.Reused)
	}
	if len(set.HostSelectors) != 1 || set.HostSelectors[0].NewSessions != dg("old-host") || len(set.Shims) != 1 || len(set.Scopes) != 4 {
		t.Fatalf("selectors/shims/scopes: %+v", set)
	}
	raw, err := Encode(set)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(dec, plan, evidence(targetSHA), inv, trust, 1); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejections(t *testing.T) {
	type mut func(*ReleaseSet, *Inventory, fakeTrust)
	cases := map[string]struct {
		mut  mut
		want Code
	}{
		"edited entry": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) { s.Entries[0].BuildID = "evil" }, CodeTampered},
		"digest re-sealed over a swapped artifact": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			for i := range s.Entries {
				if s.Entries[i].Unit == UnitGateway {
					s.Entries[i].Digest = dg("evil")
				}
			}
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"newer head substituted for target": {func(s *ReleaseSet, _ *Inventory, tr fakeTrust) {
			for i := range s.Entries {
				if s.Entries[i].Unit == UnitGateway {
					s.Entries[i].SourceSHA = newerSHA
					tr[[3]string{"gateway", "linux-x64", newerSHA}] = s.Entries[i]
				}
			}
			s.Digest, _ = s.computeDigest()
		}, CodeSubstitutedHead},
		"reused entry replaced by newer attested build": {func(s *ReleaseSet, _ *Inventory, tr fakeTrust) {
			for i := range s.Entries {
				if s.Entries[i].Unit == UnitPoller {
					s.Entries[i] = art(UnitPoller, newerSHA, "newer-poller")
					tr[[3]string{"poller", "linux-x64", newerSHA}] = s.Entries[i]
				}
			}
			s.Digest, _ = s.computeDigest()
		}, CodeSubstitutedHead},
		"omitted artifact": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			s.Entries = s.Entries[1:]
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"duplicated artifact": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			s.Entries = append(s.Entries, s.Entries[0])
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"rebuilt unit swapped for old installed artifact": {func(s *ReleaseSet, i *Inventory, _ fakeTrust) {
			for k := range s.Entries {
				if s.Entries[k].Unit == UnitGateway {
					s.Entries[k] = i.Entries[4]
				}
			}
			s.Reused = append(s.Reused, UnitGateway)
			s.Digest, _ = s.computeDigest()
		}, CodeSubstitutedHead},
		"set for another plan": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			s.PlanDigest = dg("other")
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"retained not installed": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			s.Retained = append(s.Retained, art(UnitHost, oldSHA, "ghost"))
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"live host dropped from retained": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			s.Retained = nil
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"compat metadata edited": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			for k := range s.Entries {
				if s.Entries[k].Unit == UnitGateway {
					s.Entries[k].HostProtocols = []string{"chat/9"}
				}
			}
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"selector or rollback flag edited": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			s.HostSelectors[0].NewSessions = dg("elsewhere")
			s.RollbackAllowed = !s.RollbackAllowed
			s.Digest, _ = s.computeDigest()
		}, CodeTampered},
		"missing provenance": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			for i := range s.Entries {
				if s.Entries[i].Unit == UnitGateway {
					s.Entries[i].Provenance = ""
				}
			}
			s.Digest, _ = s.computeDigest()
		}, CodeMissingProvenance},
		"unattested build": {func(_ *ReleaseSet, _ *Inventory, tr fakeTrust) {
			delete(tr, [3]string{"gateway", "linux-x64", targetSHA})
		}, CodeMissingProvenance},
		"unsupported launcher": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) {
			for k := range s.Entries {
				if s.Entries[k].Unit == UnitGateway {
					s.Entries[k].MinLauncher = 9
				}
			}
			s.Digest, _ = s.computeDigest()
		}, CodeUnsupportedVersion},
		"unsupported schema": {func(s *ReleaseSet, _ *Inventory, _ fakeTrust) { s.Schema = 2 }, CodeUnsupportedVersion},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			set, plan, inv, trust, _ := sealGateway(t)
			raw, _ := Encode(set)
			cp, _ := Decode(raw)
			tc.mut(cp, &inv, trust)
			if err := Verify(cp, plan, evidence(targetSHA), inv, trust, 1); !isCode(err, tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
	t.Run("unsupported version on decode", func(t *testing.T) {
		if _, err := Decode([]byte(`{"schema":2}`)); !isCode(err, CodeUnsupportedVersion) {
			t.Fatal(err)
		}
		if _, err := Decode([]byte(`{"schema":1,"surprise":true}`)); !isCode(err, CodeTampered) {
			t.Fatal(err)
		}
	})
	t.Run("evidence for another head", func(t *testing.T) {
		set, plan, inv, trust, _ := sealGateway(t)
		if err := Verify(set, plan, evidence(newerSHA), inv, trust, 1); !isCode(err, CodeSubstitutedHead) {
			t.Fatal(err)
		}
	})
}

func TestSealRejectsBadBuilds(t *testing.T) {
	r := request(edited(map[string]string{"operator-gateway/gateway.py": "print(2)\n"}))
	p, _ := NewPlan(r)
	good := art(UnitGateway, targetSHA, "g")
	newer := good
	newer.SourceSHA = newerSHA
	noProv := good
	noProv.Provenance = ""
	future := good
	future.MinLauncher = 7
	extra := art(UnitPoller, targetSHA, "p")
	cases := map[string]struct {
		builds []Artifact
		want   Code
	}{
		"none":           {nil, CodeBadBuild},
		"newer head":     {[]Artifact{newer}, CodeSubstitutedHead},
		"no provenance":  {[]Artifact{noProv}, CodeMissingProvenance},
		"unsupported":    {[]Artifact{future}, CodeUnsupportedVersion},
		"unplanned unit": {[]Artifact{good, extra}, CodeBadBuild},
		"duplicate":      {[]Artifact{good, good}, CodeBadBuild},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Seal(p, r.Evidence, r.Inventory, tc.builds, 1); !isCode(err, tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
	t.Run("tampered plan", func(t *testing.T) {
		cp := *p
		cp.Units = append([]UnitPlan(nil), p.Units...)
		for i := range cp.Units {
			if cp.Units[i].Unit == UnitGateway {
				cp.Units[i].Action = ActionReuse
			}
		}
		if _, err := Seal(&cp, r.Evidence, r.Inventory, []Artifact{good}, 1); !isCode(err, CodeTampered) {
			t.Fatal(err)
		}
	})
}

func TestCompatibility(t *testing.T) {
	r := request(edited(map[string]string{"backend/internal/daemonpkg/d.go": "package d\n"}))
	p, err := NewPlan(r)
	if err != nil {
		t.Fatal(err)
	}
	builds := func(f func(d *Artifact)) []Artifact {
		var out []Artifact
		for _, u := range []Unit{UnitCLI, UnitDaemon, UnitDesktop} {
			a := art(u, targetSHA, "new-"+string(u))
			if u == UnitDaemon && f != nil {
				f(&a)
			}
			out = append(out, a)
		}
		return out
	}
	t.Run("no common host protocol blocks", func(t *testing.T) {
		_, err := Seal(p, r.Evidence, r.Inventory, builds(func(d *Artifact) { d.HostProtocols = []string{"chat/2"} }), 1)
		if !isCode(err, CodeBlocked) {
			t.Fatal(err)
		}
	})
	t.Run("unreadable pending record blocks", func(t *testing.T) {
		_, err := Seal(p, r.Evidence, r.Inventory, builds(func(d *Artifact) { d.PendingRecords = []int{1} }), 1)
		if !isCode(err, CodeBlocked) {
			t.Fatal(err)
		}
	})
	t.Run("schema the new daemon cannot read blocks", func(t *testing.T) {
		r2 := r
		r2.Inventory = inventory()
		r2.Inventory.Entries[0].SchemaWrite = Range{1, 9}
		p2, _ := NewPlan(r2)
		if _, err := Seal(p2, r2.Evidence, r2.Inventory, builds(nil), 1); !isCode(err, CodeBlocked) {
			t.Fatal(err)
		}
	})
	t.Run("new reader lower bound above installed writer blocks", func(t *testing.T) {
		_, err := Seal(p, r.Evidence, r.Inventory, builds(func(d *Artifact) { d.SchemaRead = Range{2, 5} }), 1)
		if !isCode(err, CodeBlocked) {
			t.Fatal(err)
		}
	})
	t.Run("old reader lower bound above new writer prohibits rollback", func(t *testing.T) {
		r2 := r
		r2.Inventory = inventory()
		r2.Inventory.Entries[0].SchemaRead = Range{2, 5}
		r2.Inventory.Entries[0].SchemaWrite = Range{2, 5}
		p2, _ := NewPlan(r2)
		set, err := Seal(p2, r2.Evidence, r2.Inventory, builds(nil), 1)
		if err != nil {
			t.Fatal(err)
		}
		if set.RollbackAllowed {
			t.Fatal("old reader cannot read schema 1 written by the new daemon")
		}
	})
	t.Run("additive writes prohibit rollback", func(t *testing.T) {
		set, err := Seal(p, r.Evidence, r.Inventory, builds(func(d *Artifact) {
			d.SchemaWrite = Range{1, 6}
			d.SchemaRead = Range{1, 6}
			d.PendingRecords = []int{1, 2, 3}
		}), 1)
		if err != nil {
			t.Fatal(err)
		}
		if set.RollbackAllowed {
			t.Fatal("rollback must be prohibited when the old reader cannot honor new records")
		}
		if len(set.HostSelectors) != 1 || set.HostSelectors[0].NewSessions != dg("old-host") {
			t.Fatalf("host selector must keep serving the unchanged host: %+v", set.HostSelectors)
		}
	})
}

func TestHostRebuildRetainsLiveHostAndShim(t *testing.T) {
	r := request(edited(map[string]string{"backend/internal/adapters/runtime/ptyexec/p.go": "package ptyexec\n\nvar X = 1\n"}))
	p, _ := NewPlan(r)
	newHost := art(UnitHost, targetSHA, "new-host")
	set, err := Seal(p, r.Evidence, r.Inventory, []Artifact{newHost}, 1)
	if err != nil {
		t.Fatal(err)
	}
	sel := set.HostSelectors[0]
	if sel.NewSessions != newHost.Digest || !reflect.DeepEqual(sel.Retained, []string{dg("old-host")}) {
		t.Fatalf("selector %+v", sel)
	}
	if len(set.Retained) != 1 || set.Retained[0].Digest != dg("old-host") || set.Shims[0].Digest != dg("old-host") {
		t.Fatalf("retained %+v shims %+v", set.Retained, set.Shims)
	}
}

func TestLiveHostWithoutInventoryBlocks(t *testing.T) {
	r := request(edited(map[string]string{"operator-gateway/gateway.py": "2"}))
	r.Inventory.LiveHostDigests = append(r.Inventory.LiveHostDigests, dg("ghost"))
	p, _ := NewPlan(r)
	if _, err := Seal(p, r.Evidence, r.Inventory, []Artifact{art(UnitGateway, targetSHA, "g")}, 1); !isCode(err, CodeBlocked) {
		t.Fatal(err)
	}
}

func TestDiscardChangesNothing(t *testing.T) {
	r := request(edited(map[string]string{"operator-gateway/gateway.py": "2"}))
	before := inventory()
	p1, _ := NewPlan(r)
	p2, _ := NewPlan(r)
	if p1.Digest != p2.Digest {
		t.Fatal("plan must be deterministic")
	}
	if _, err := Seal(p1, r.Evidence, r.Inventory, []Artifact{art(UnitGateway, targetSHA, "g")}, 1); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.Inventory, before) {
		t.Fatal("installed inventory was modified")
	}
}

func TestGitSource(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		out, err := runGit(dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "empty")
	sha := run("rev-parse", "HEAD")
	src := GitSource{Repo: dir}
	tree, err := src.Tree(sha)
	if err != nil {
		t.Fatal(err)
	}
	if files, err := tree.Files(); err != nil || len(files) != 0 {
		t.Fatalf("files %v %v", files, err)
	}
	if _, err := src.Tree("HEAD"); !isCode(err, CodeBadTarget) {
		t.Fatalf("a ref name must be refused: %v", err)
	}
	if _, err := src.Tree(newerSHA); !isCode(err, CodeSource) {
		t.Fatalf("unknown commit: %v", err)
	}
}

func TestUnitAbsentFromInstalledSourceIsRebuilt(t *testing.T) {
	old := baseFiles()
	delete(old, "backend/internal/lab/observe/scmjobs/s.go")
	r := request(edited(nil))
	r.Source = MapSource{baseSHA: old, targetSHA: edited(nil)}
	p, err := NewPlan(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := rebuilt(p); !reflect.DeepEqual(got, []Unit{UnitPoller}) {
		t.Fatalf("got %v", got)
	}
}

func TestEveryPlatformSourceIsCompared(t *testing.T) {
	r := request(edited(map[string]string{"backend/internal/lab/observe/scmjobs/s.go": "package scmjobs\n\nvar X = 1\n"}))
	// Poller on a second platform was installed from an older revision whose
	// scmjobs differs; the lexicographically first platform matches base.
	oldPoller := art(UnitPoller, oldSHA, "old-poller-2")
	oldPoller.Platform = "darwin-arm64"
	r.Inventory.Entries = append(r.Inventory.Entries, oldPoller)
	r.Platforms = []string{"linux-x64", "darwin-arm64"}
	r.Source = MapSource{baseSHA: baseFiles(), oldSHA: edited(map[string]string{"backend/internal/lab/observe/scmjobs/s.go": "package scmjobs\n\nvar X = 1\n"}), targetSHA: edited(map[string]string{"backend/internal/lab/observe/scmjobs/s.go": "package scmjobs\n\nvar X = 1\n", "operator-gateway/gateway.py": "2"})}
	p, err := NewPlan(r)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, f := range p.Report.Findings {
		codes = append(codes, f.Code)
	}
	if !strings.Contains(strings.Join(codes, " "), "mixed_source_revisions") {
		t.Fatalf("codes %v", codes)
	}
	// Against the base revision the poller changed, so it must be rebuilt even
	// though the other platform's installed source already matches the target.
	if got := rebuilt(p); !reflect.DeepEqual(got, []Unit{UnitGateway, UnitPoller}) {
		t.Fatalf("got %v", got)
	}
}
