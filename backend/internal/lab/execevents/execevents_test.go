package execevents

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)

func TestRedactRejectsSensitiveShapes(t *testing.T) {
	for _, bad := range []string{
		"/home/alice/work", "C:\\Users\\a", "gh" + "p_abcdef", "s" + "k-live-1", "Bear" + "er abc",
		"ey" + "JhbGciOi", "TOKEN" + "=abc", "fix the bug in main.go", "line\nbreak",
		strings.Repeat("a", 129), "a b",
		"AI" + "zaSyA1234567890abcdefghijklmnopqrstu", "glp" + "at-abc", "AS" + "IAIOSFODNN7EXAMPLE", "AK" + "IAIOSFODNN7EXAMPLE", "AI" + "DAJQABLZS4A3QDU576Q", "ya" + "29.a0AfH6SMBxQ1w2e3r4t5y6u7i8o9p0", "head.QWERTYUIOPASDFGHJKLZXCVBNM.sig", strings.Repeat("zQ9", 12),
	} {
		if v, ok := Redact(bad); ok || v != RedactedMarker {
			t.Errorf("Redact(%q) = %q,%v", bad, v, ok)
		}
	}
	for _, good := range []string{"", "trace-1", "sha256:abc123", "sha256:" + strings.Repeat("ab", 32), "plan-2026.12.24", "v1.2.3", "root_hash.9"} {
		if v, ok := Redact(good); !ok || v != good {
			t.Errorf("Redact(%q) = %q,%v", good, v, ok)
		}
	}
}

func TestSanitizeIdempotentAndClamps(t *testing.T) {
	e, n := Sanitize(Event{Kind: "bogus", Actor: "root", Reason: "/etc/passwd", LatencyMS: -5, TaskID: "t1"})
	if n != 3 || e.Kind != "unknown" || e.Actor != ActorUnknown || e.Reason != RedactedMarker || e.LatencyMS != 0 || e.TaskID != "t1" {
		t.Fatalf("got %+v n=%d", e, n)
	}
	e2, _ := Sanitize(e)
	if e2 != e {
		t.Fatal("not idempotent")
	}
}

func TestSinkNeverWritesRawSecrets(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSink(dir, DefaultLimits, WithClock(func() time.Time { return t0 }), WithFreeSpace(nil))
	if err := s.Emit(Event{Kind: KindSend, Reason: "gh" + "p_secret_token", SessionID: "/home/u/.ao/s1"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	raw, _ := os.ReadFile(filepath.Join(dir, "execevents-000000000001.jsonl"))
	if strings.Contains(string(raw), "gh"+"p_") || strings.Contains(string(raw), "/home/") {
		t.Fatalf("leak: %s", raw)
	}
	if s.Stats().Redacted != 2 {
		t.Fatalf("stats %+v", s.Stats())
	}
}

func TestRotationBoundsSizeAndAge(t *testing.T) {
	dir := t.TempDir()
	now := t0
	lim := Limits{MaxBytes: 2000, MaxAge: time.Hour, SegmentSize: 400}
	s, _ := OpenSink(dir, lim, WithClock(func() time.Time { return now }), WithFreeSpace(nil))
	for i := 0; i < 200; i++ {
		_ = s.Emit(Event{Kind: KindClaim, TraceID: "trace", TaskID: "task"})
	}
	s.Close()
	var total int64
	ents, _ := os.ReadDir(dir)
	for _, de := range ents {
		info, _ := de.Info()
		total += info.Size()
	}
	if total > lim.MaxBytes || s.Stats().Pruned == 0 {
		t.Fatalf("total=%d stats=%+v", total, s.Stats())
	}
	// Age: everything older than MaxAge goes on next rotation.
	for _, de := range ents {
		os.Chtimes(filepath.Join(dir, de.Name()), t0.Add(-2*time.Hour), t0.Add(-2*time.Hour))
	}
	s2, _ := OpenSink(dir, lim, WithClock(func() time.Time { return now }), WithFreeSpace(nil))
	_ = s2.Emit(Event{Kind: KindClaim})
	s2.Close()
	ents, _ = os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("old segments survived: %d", len(ents))
	}
}

func TestSinkLeavesOtherFilesAlone(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "recovery-evidence.db")
	os.WriteFile(keep, []byte("x"), 0o600)
	os.Chtimes(keep, t0.Add(-999*time.Hour), t0.Add(-999*time.Hour))
	s, _ := OpenSink(dir, Limits{MaxBytes: 500, MaxAge: time.Hour, SegmentSize: 200}, WithClock(func() time.Time { return t0 }), WithFreeSpace(nil))
	for i := 0; i < 50; i++ {
		_ = s.Emit(Event{Kind: KindHold})
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("recovery evidence pruned")
	}
}

func TestFullDiskDropsWithoutFailingCaller(t *testing.T) {
	dir := t.TempDir()
	free := int64(10 << 20)
	lim := DefaultLimits
	s, _ := OpenSink(dir, lim, WithFreeSpace(func(string) (int64, error) { return free, nil }))
	if err := s.Emit(Event{Kind: KindDecision}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("below reserve should refuse, got %v", err)
	}
	free = 1 << 30
	if err := s.Emit(Event{Kind: KindDecision}); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if st.FullDrops != 1 || st.Written != 1 || st.Dropped != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestWriteErrorStartsFreshSegment(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSink(dir, DefaultLimits, WithFreeSpace(nil))
	_ = s.Emit(Event{Kind: KindDecision})
	s.file.Close() // simulate the descriptor failing (as ENOSPC would)
	if err := s.Emit(Event{Kind: KindDecision}); err == nil {
		t.Fatal("expected error")
	}
	if err := s.Emit(Event{Kind: KindDecision}); err != nil {
		t.Fatalf("should recover: %v", err)
	}
	if s.Stats().Dropped != 1 {
		t.Fatalf("%+v", s.Stats())
	}
}

func TestDisableExportKeepsEvidence(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSink(dir, DefaultLimits, WithFreeSpace(nil))
	_ = s.Emit(Event{Kind: KindDecision, TraceID: "a"})
	s.SetExportEnabled(false)
	if err := s.Emit(Event{Kind: KindDecision}); !errors.Is(err, ErrExportDisabled) {
		t.Fatal(err)
	}
	evs, _ := ReadAll(dir)
	if len(evs) != 1 || s.Stats().DisabledDrops != 1 || s.Stats().Pruned != 0 {
		t.Fatalf("%v %+v", evs, s.Stats())
	}
	s.SetExportEnabled(true)
	if err := s.Emit(Event{Kind: KindReceipt}); err != nil {
		t.Fatal(err)
	}
}

func TestReadAllToleratesTornAndNewerFields(t *testing.T) {
	dir := t.TempDir()
	good, _ := json.Marshal(map[string]any{"time": t0, "kind": "decision", "futureField": 7})
	os.WriteFile(filepath.Join(dir, "execevents-000000000001.jsonl"),
		[]byte(string(good)+"\n{\"kind\":\"se"+"\n\n"), 0o600)
	evs, err := ReadAll(dir)
	if err != nil || len(evs) != 1 || evs[0].Kind != KindDecision {
		t.Fatalf("%v %v", evs, err)
	}
}

func TestConcurrentEmitRace(t *testing.T) {
	s, _ := OpenSink(t.TempDir(), Limits{MaxBytes: 1 << 20, MaxAge: time.Hour, SegmentSize: 2048}, WithFreeSpace(nil))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = s.Emit(Event{Kind: KindSend})
				if j == 50 {
					s.SetExportEnabled(j%2 == 0)
				}
				_ = s.Stats()
			}
		}()
	}
	wg.Wait()
}

func TestCountersCardinalityBounded(t *testing.T) {
	c := DefaultCounters()
	for i := 0; i < 5000; i++ {
		c.ObserveEvent(Event{Kind: Kind("k" + string(rune('a'+i%26))), Disposition: "id-" + strings.Repeat("x", i%50)})
	}
	snap := c.Snapshot()
	if len(snap) > 3 {
		t.Fatalf("unbounded series: %v", snap)
	}
	small := NewCounters([]string{"m"}, map[string][]string{"a": {"1", "2", "3"}}, 2)
	small.Inc("m", "a", "1")
	small.Inc("m", "a", "2")
	small.Inc("m", "a", "3")
	if small.Snapshot()[OverflowKey] != 1 {
		t.Fatalf("%v", small.Snapshot())
	}
}

// fixture: one fake effect, decided by version 1.0 and received by 1.1.
func fakeEffect(trace string) []Event {
	mk := func(i int, k Kind, v string) Event {
		return Event{Time: t0.Add(time.Duration(i) * time.Second), Kind: k, TraceID: trace, TaskID: "t", AttemptID: "a", Version: v, Actor: ActorDaemon}
	}
	return []Event{mk(0, KindDecision, "1.0"), mk(1, KindCommit, "1.0"), mk(2, KindClaim, "1.0"),
		mk(3, KindSend, "1.0"), mk(4, KindAdopt, "1.1"), mk(5, KindProof, "1.1"), mk(6, KindReceipt, "1.1")}
}

func TestFollowAcrossVersionsThroughSink(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSink(dir, DefaultLimits, WithFreeSpace(nil))
	for _, e := range fakeEffect("tr1") {
		_ = s.Emit(e)
	}
	_ = s.Emit(Event{Time: t0, Kind: KindDecision, TraceID: "other"})
	s.Close()
	evs, _ := ReadAll(dir)
	ch := Follow(evs, "tr1", t0.Add(time.Minute), time.Minute)
	if !ch.Complete || len(ch.Events) != 7 || len(ch.Versions) != 2 || len(ch.Gaps) != 0 {
		t.Fatalf("%+v", ch)
	}
	if got := Traces(evs); len(got) != 2 {
		t.Fatal(got)
	}
}

func TestFollowDetectsGaps(t *testing.T) {
	e := fakeEffect("x")
	if g := Follow(e[:4], "x", t0.Add(time.Hour), time.Minute).Gaps; len(g) != 1 || g[0] != "missing_receipt" {
		t.Fatal(g)
	}
	if g := Follow(e[:4], "x", t0.Add(time.Second), time.Minute).Gaps; len(g) != 0 {
		t.Fatal("pending within window must not flag", g)
	}
	if g := Follow(e[3:], "x", t0, 0).Gaps; len(g) != 1 || g[0] != "missing_decision" {
		t.Fatal(g)
	}
	dup := append(fakeEffect("x"), Event{Time: t0.Add(9 * time.Second), Kind: KindReceipt, TraceID: "x"})
	if ch := Follow(dup, "x", t0, 0); ch.Complete || ch.Gaps[0] != "multiple_receipts" {
		t.Fatalf("%+v", ch)
	}
	early := []Event{{Time: t0, Kind: KindReceipt, TraceID: "x"}, {Time: t0.Add(time.Second), Kind: KindDecision, TraceID: "x"}}
	if ch := Follow(early, "x", t0, 0); ch.Complete || ch.Gaps[0] != "receipt_before_decision" {
		t.Fatalf("%+v", ch)
	}
}

func alertCodes(as []Alert) map[string]bool {
	m := map[string]bool{}
	for _, a := range as {
		m[a.Code] = true
	}
	return m
}

func TestHealthyHTTPStalledRelease(t *testing.T) {
	now := t0
	iv := map[Scope]time.Duration{ScopeRelease: time.Minute, ScopeObserve: time.Minute, ScopeWrite: time.Minute}
	m := NewMonitor(func() time.Time { return now }, iv, time.Hour)
	m.Quota("provider-a", now)
	m.Alive()
	m.Progress(ScopeWrite, "v1", 0, 0)
	m.Progress(ScopeObserve, "v1", 0, 0)
	m.Progress(ScopeRelease, "v1", 3, 30*time.Second)
	if _, as := m.Evaluate(); len(as) != 0 {
		t.Fatalf("%v", as)
	}
	now = t0.Add(3 * time.Minute)
	m.Alive()
	m.Progress(ScopeWrite, "v1", 0, 0)
	m.Progress(ScopeObserve, "v1", 0, 0)
	m.Quota("provider-a", now)
	live, age := m.Live()
	rs, as := m.Evaluate()
	codes := alertCodes(as)
	if !live || age != 0 || !codes[AlertStalledRelease] || len(as) != 1 {
		t.Fatalf("%v %v", rs, as)
	}
	for _, r := range rs {
		if r.Scope == ScopeRelease && r.State != StateStale {
			t.Fatal(r)
		}
	}
}

func TestStaleObserverWithinTwoIntervalsIsNotAlert(t *testing.T) {
	now := t0
	m := NewMonitor(func() time.Time { return now }, map[Scope]time.Duration{ScopeObserve: time.Minute}, 0)
	m.Quota("q", now)
	m.Progress(ScopeObserve, "v1", 2, time.Second)
	now = t0.Add(90 * time.Second)
	if codes := alertCodes(func() []Alert { _, a := m.Evaluate(); return a }()); len(codes) != 0 {
		t.Fatal(codes)
	}
	now = t0.Add(121 * time.Second)
	_, as := m.Evaluate()
	if !alertCodes(as)[AlertStaleObserver] {
		t.Fatal(as)
	}
}

func TestUnknownScopeHolds(t *testing.T) {
	m := NewMonitor(func() time.Time { return t0 }, map[Scope]time.Duration{ScopeAdmit: time.Minute}, 0)
	rs, as := m.Evaluate()
	if rs[0].State != StateUnknown || !alertCodes(as)[AlertScopeUnknown] || !alertCodes(as)[AlertQuotaAbsent] {
		t.Fatal(rs, as)
	}
	m.Pending(ScopeAdmit, 2, time.Minute)
	if rs, _ := m.Evaluate(); rs[0].State != StateStale {
		t.Fatal("pending work with no success must be stale", rs)
	}
}

func TestDroppedTelemetryAndQuotaStale(t *testing.T) {
	now := t0
	dir := t.TempDir()
	s, _ := OpenSink(dir, DefaultLimits, WithFreeSpace(nil))
	m := NewMonitor(func() time.Time { return now }, nil, time.Minute)
	m.Quota("p", now)
	m.ObserveSink(s.Stats())
	if _, as := m.Evaluate(); len(as) != 0 {
		t.Fatal(as)
	}
	s.SetExportEnabled(false)
	_ = s.Emit(Event{Kind: KindHold})
	m.ObserveSink(s.Stats())
	now = t0.Add(2 * time.Minute)
	_, as := m.Evaluate()
	c := alertCodes(as)
	if !c[AlertDroppedTelemetry] || !c[AlertQuotaStale] {
		t.Fatal(as)
	}
	m.ObserveSink(s.Stats()) // no new drops
	if _, as := m.Evaluate(); alertCodes(as)[AlertDroppedTelemetry] {
		t.Fatal("alert should clear once drops stop")
	}
}

func TestImmediateAlertsAndMismatch(t *testing.T) {
	m := NewMonitor(func() time.Time { return t0 }, nil, 0)
	m.Quota("p", t0)
	m.Versions("1.0", "1.1")
	m.Flag(true, true, 2)
	_, as := m.Evaluate()
	imm := 0
	for _, a := range as {
		if a.Immediate {
			imm++
		}
	}
	if imm != 3 || !alertCodes(as)[AlertVersionMismatch] {
		t.Fatal(as)
	}
}

func TestCountersRejectIdentifiersInNamesAndLabels(t *testing.T) {
	c := DefaultCounters()
	c.Inc("task-1234", "session-abcd", "x", "kind", "send")
	c.Inc("events_total", "task-1234", "secret")
	snap := c.Snapshot()
	for k := range snap {
		if strings.Contains(k, "task-1234") || strings.Contains(k, "session-abcd") || strings.Contains(k, "secret") {
			t.Fatalf("identifier leaked into series key: %q", k)
		}
	}
	if snap["other|kind=send"] != 1 || snap["events_total"] != 1 {
		t.Fatalf("%v", snap)
	}
}

func TestUnknownFreeSpaceDropsEvents(t *testing.T) {
	s, _ := OpenSink(t.TempDir(), DefaultLimits, WithFreeSpace(func(string) (int64, error) { return 0, errors.New("probe failed") }))
	if err := s.Emit(Event{Kind: KindHold}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("got %v", err)
	}
	if st := s.Stats(); st.Written != 0 || st.FullDrops != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestActiveSegmentRotatesAtMaxAge(t *testing.T) {
	dir := t.TempDir()
	now := t0
	lim := Limits{MaxBytes: 1 << 20, MaxAge: time.Hour, SegmentSize: 1 << 20}
	s, _ := OpenSink(dir, lim, WithClock(func() time.Time { return now }), WithFreeSpace(nil))
	_ = s.Emit(Event{Kind: KindHold})
	first := filepath.Join(dir, "execevents-000000000001.jsonl")
	os.Chtimes(first, t0, t0)
	now = t0.Add(2 * time.Hour)
	if err := s.Emit(Event{Kind: KindHold}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != "execevents-000000000002.jsonl" {
		t.Fatalf("expired active segment kept: %v", ents)
	}
}

func TestFailedRemovalKeepsCapAndRefusesRotation(t *testing.T) {
	dir := t.TempDir()
	lim := Limits{MaxBytes: 1000, MaxAge: time.Hour, SegmentSize: 300}
	s, _ := OpenSink(dir, lim, WithClock(func() time.Time { return t0 }), WithFreeSpace(nil))
	s.remove = func(string) error { return errors.New("permission denied") }
	var refused bool
	for i := 0; i < 100; i++ {
		if err := s.Emit(Event{Kind: KindHold, TraceID: "trace-x"}); errors.Is(err, ErrNoSpace) {
			refused = true
		}
	}
	s.Close()
	var total int64
	ents, _ := os.ReadDir(dir)
	for _, de := range ents {
		info, _ := de.Info()
		total += info.Size()
	}
	if !refused || total > lim.MaxBytes || s.Stats().Pruned != 0 {
		t.Fatalf("refused=%v total=%d stats=%+v", refused, total, s.Stats())
	}
	// Once removal works again the sink recovers.
	s.remove = os.Remove
	if err := s.Emit(Event{Kind: KindHold}); err != nil {
		t.Fatalf("should recover: %v", err)
	}
}

func TestLimitRelationshipAndOversizedEvents(t *testing.T) {
	if _, err := OpenSink(t.TempDir(), Limits{MaxBytes: 100, MaxAge: time.Hour, SegmentSize: 200}); err == nil {
		t.Fatal("SegmentSize > MaxBytes must be refused")
	}
	dir := t.TempDir()
	lim := Limits{MaxBytes: 400, MaxAge: time.Hour, SegmentSize: 200}
	s, _ := OpenSink(dir, lim, WithFreeSpace(nil))
	big := Event{Kind: KindHold, TraceID: "t", Scope: strings.Repeat("a", 128), Reason: strings.Repeat("b", 128)}
	if err := s.Emit(big); !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("got %v", err)
	}
	if st := s.Stats(); st.Oversized != 1 || st.Written != 0 || st.Dropped != 1 {
		t.Fatalf("%+v", st)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatal("oversized event must not create a segment")
	}
	if err := s.Emit(Event{Kind: KindHold}); err != nil {
		t.Fatal(err)
	}
}
