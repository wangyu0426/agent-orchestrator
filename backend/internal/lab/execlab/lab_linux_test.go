//go:build linux

package execlab

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMain(m *testing.M) {
	if MaybeRunHelper() {
		return
	}
	os.Exit(m.Run())
}

func run(t *testing.T, l Layout, c Case) Report {
	t.Helper()
	rep, err := Run(t.TempDir(), l, c)
	if err != nil {
		t.Fatalf("%s/%s: %v", l, c, err)
	}
	return rep
}

func hostEntries(inv Inventory) []Entry {
	var out []Entry
	for _, e := range inv {
		if e.Role == "provider" {
			out = append(out, e)
		}
	}
	return out
}

func controller(inv Inventory, release string) Entry {
	for _, e := range inv {
		if e.Role == "controller" && e.Release == release {
			return e
		}
	}
	return Entry{}
}

// Survival is read before Restore runs, so a surviving host is never mistaken
// for a restored one.
func TestDaemonOnlyTerminationLeavesHostsAlive(t *testing.T) {
	for _, l := range []Layout{LayoutShared, LayoutIsolated} {
		rep := run(t, l, CaseDaemonTermination)
		if controller(rep.AfterFault, "v1").Alive {
			t.Fatalf("%s: controller survived", l)
		}
		for _, h := range hostEntries(rep.AfterFault) {
			if !h.Alive || !h.ToolAlive {
				t.Fatalf("%s: host %s lost (alive=%v tool=%v)", l, h.Native, h.Alive, h.ToolAlive)
			}
		}
		for n, m := range rep.Restore {
			if m != "adopted" {
				t.Fatalf("%s: %s restore=%s, want adopted", l, n, m)
			}
		}
		if rep.Calls["provider.launch"] != 2 || rep.Calls["provider.adopt"] != 2 {
			t.Fatalf("calls = %v", rep.Calls)
		}
		// Same birth IDs before and after: adoption, not respawn.
		before, after := hostEntries(rep.Before), hostEntries(rep.AfterRestore)
		for i := range before {
			if before[i].Birth != after[i].Birth {
				t.Fatalf("host %s birth changed", before[i].Native)
			}
		}
		if controller(rep.AfterRestore, "v2").Birth == controller(rep.Before, "v1").Birth {
			t.Fatal("v2 controller must have a new birth")
		}
	}
}

func TestQuitStopsHostsButPreservesRecords(t *testing.T) {
	rep := run(t, LayoutIsolated, CaseQuit)
	for _, h := range hostEntries(rep.AfterFault) {
		if h.Alive || h.ToolAlive {
			t.Fatalf("quit left %s running", h.Native)
		}
	}
	for n, m := range rep.Restore {
		if m != "relaunched" {
			t.Fatalf("%s restore=%s, want relaunched", n, m)
		}
	}
	if rep.Calls["quit.stop_agent"] != 2 || rep.Calls["provider.launch"] != 4 {
		t.Fatalf("calls = %v", rep.Calls)
	}
	// Relaunch keeps native IDs but takes new births.
	for _, e := range hostEntries(rep.AfterRestore) {
		if e.Release == "v2" && e.Birth == "birth-2" {
			t.Fatal("relaunched host reused birth")
		}
	}
}

func TestWholeServiceStopRespectsScopeLayout(t *testing.T) {
	// Negative control: hosts in the service scope are removed with it.
	shared := run(t, LayoutShared, CaseServiceStop)
	for _, h := range hostEntries(shared.AfterFault) {
		if h.Alive || h.ToolAlive {
			t.Fatalf("shared layout: host %s survived service stop", h.Native)
		}
	}
	for n, m := range shared.Restore {
		if m != "relaunched" {
			t.Fatalf("shared %s restore=%s", n, m)
		}
	}
	iso := run(t, LayoutIsolated, CaseServiceStop)
	if controller(iso.AfterFault, "v1").Alive {
		t.Fatal("service stop left controller")
	}
	for _, h := range hostEntries(iso.AfterFault) {
		if !h.Alive || !h.ToolAlive {
			t.Fatalf("isolated layout: host %s lost", h.Native)
		}
	}
	for n, m := range iso.Restore {
		if m != "adopted" {
			t.Fatalf("isolated %s restore=%s", n, m)
		}
	}
}

func TestFailedProbeIsNotDeath(t *testing.T) {
	rep := run(t, LayoutShared, CaseFailedProbe)
	for n, v := range rep.Verdicts {
		if v != "unavailable" {
			t.Fatalf("%s verdict=%s", n, v)
		}
	}
	for _, h := range hostEntries(rep.AfterFault) {
		if !h.Alive {
			t.Fatal("failed probe must not touch hosts")
		}
	}
	if rep.Restore != nil || rep.OutageSeconds != 0 || rep.Calls["provider.launch"] != 2 {
		t.Fatalf("unexpected restore/outage/launch: %+v", rep)
	}
}

func TestOutageBacklogAndBindingsAreRecorded(t *testing.T) {
	rep := run(t, LayoutIsolated, CaseDaemonTermination)
	if rep.OutageSeconds != 10 || rep.RequestsQueued != 2 || rep.RequestsDrained != 2 {
		t.Fatalf("outage=%d queued=%d drained=%d", rep.OutageSeconds, rep.RequestsQueued, rep.RequestsDrained)
	}
	if want := []string{"s1", "s2"}; !reflect.DeepEqual(rep.QueuedSessions, want) || !reflect.DeepEqual(rep.DrainedSessions, want) {
		t.Fatalf("backlog attribution queued=%v drained=%v", rep.QueuedSessions, rep.DrainedSessions)
	}
	if !reflect.DeepEqual(rep.BindingsBefore, rep.BindingsAfter) || len(rep.BindingsAfter) != 2 {
		t.Fatalf("bindings changed: %+v -> %+v", rep.BindingsBefore, rep.BindingsAfter)
	}
	for _, b := range rep.BindingsAfter {
		if rep.WorktreeHeads[b.Session] != b.Head {
			t.Fatalf("worktree head for %s drifted", b.Session)
		}
	}
}

func TestReportsAreDeterministicAndPreservedByDigest(t *testing.T) {
	a := run(t, LayoutIsolated, CaseDaemonTermination)
	b := run(t, LayoutIsolated, CaseDaemonTermination)
	da, _, err := a.Digest()
	if err != nil {
		t.Fatal(err)
	}
	db, _, _ := b.Digest()
	if da != db {
		t.Fatalf("digest not deterministic: %s vs %s", da, db)
	}
	dir := t.TempDir()
	d, err := Preserve(dir, a)
	if err != nil || d != da {
		t.Fatalf("preserve: %s %v", d, err)
	}
	if err := Verify(filepath.Join(dir, d+".json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, d+".json"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(filepath.Join(dir, d+".json")); err == nil {
		t.Fatal("tampered result verified")
	}
}

func TestGitIgnoresInheritedRepositoryRouting(t *testing.T) {
	outer := t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(outer, "nope.git"))
	t.Setenv("GIT_WORK_TREE", outer)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := newRepo(repo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		t.Fatalf("repo not created in requested dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outer, "nope.git")); err == nil {
		t.Fatal("inherited GIT_DIR was honored")
	}
}

func TestPreserveNeverOverwrites(t *testing.T) {
	r := run(t, LayoutIsolated, CaseFailedProbe)
	dir := t.TempDir()
	d, _, _ := r.Digest()
	path := filepath.Join(dir, d+".json")
	if err := os.WriteFile(path, []byte("existing"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := Preserve(dir, r); err == nil {
		t.Fatal("expected error for unreadable/mismatched existing file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "existing" {
		t.Fatalf("existing file modified: %q", b)
	}
}

func TestCloseDestroysScratchAndProcesses(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lab")
	f, err := NewFixture(dir, LayoutIsolated)
	if err != nil {
		t.Fatal(err)
	}
	var procs []*Proc
	procs = append(procs, f.Controller)
	for _, s := range f.Sessions {
		procs = append(procs, s.Host)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("scratch survived: %v", err)
	}
	for _, p := range procs {
		if p.Alive() || p.ToolAlive() {
			t.Fatalf("%s %s still running", p.Role, p.Native)
		}
	}
}

func TestUnknownCaseFailsAndCleansUp(t *testing.T) {
	scratch := t.TempDir()
	if _, err := Run(scratch, LayoutShared, "bogus"); err == nil {
		t.Fatal("expected error")
	}
	if left, _ := os.ReadDir(scratch); len(left) != 0 {
		t.Fatalf("scratch not cleaned: %v", left)
	}
}

func TestGroupAliveSeesDescendantsAfterLeaderExit(t *testing.T) {
	f, err := NewFixture(filepath.Join(t.TempDir(), "lab"), LayoutIsolated)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	h := f.Sessions[0].Host
	if !groupAlive(h.PID) {
		t.Fatal("running group reported dead")
	}
	if err := f.Sup.KillProc(h); err != nil { // leader only; tool survives
		t.Fatal(err)
	}
	if !groupAlive(h.PID) {
		t.Fatal("tool descendant not seen after leader exit")
	}
	if err := killTree(h, 9); err != nil {
		t.Fatal(err)
	}
	if groupAlive(h.PID) {
		t.Fatal("group still alive after killTree")
	}
}

func TestInvalidLayoutRejectedBeforeAnyResource(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lab")
	if _, err := NewFixture(dir, Layout("typo")); err == nil {
		t.Fatal("expected error for unsupported layout")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("resources created for invalid layout: %v", err)
	}
	scratch := t.TempDir()
	if _, err := Run(scratch, Layout("typo"), CaseQuit); err == nil {
		t.Fatal("Run accepted unsupported layout")
	}
	if left, _ := os.ReadDir(scratch); len(left) != 0 {
		t.Fatalf("scratch not cleaned: %v", left)
	}
}
