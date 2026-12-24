package buildplan

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
)

// Seal pins the release set for plan from trusted builds of the rebuilt units.
// builds must cover each rebuilt unit on each platform exactly once, at the
// plan's target SHA. Unaffected units keep their installed entries. Sealing is
// refused while the plan has a blocker. launcher is the launcher generation the
// set will run under. Sealing writes nothing and selects nothing.
func Seal(plan *Plan, ev Evidence, inv Inventory, builds []Artifact, launcher int) (*ReleaseSet, error) {
	if plan == nil || plan.Schema != SchemaVersion {
		return nil, reject(CodeUnsupportedVersion, "plan schema is not %d", SchemaVersion)
	}
	if want, err := plan.computeDigest(); err != nil || want != plan.Digest {
		return nil, reject(CodeTampered, "plan digest does not match its content")
	}
	if err := checkEvidence(plan.TargetSHA, ev); err != nil {
		return nil, err
	}
	if plan.Report.Blocked() {
		return nil, reject(CodeBlocked, "plan has blockers")
	}

	need := map[[2]string]bool{}
	reuse := map[Unit]bool{}
	for _, u := range plan.Units {
		if u.Action == ActionRebuild {
			for _, p := range plan.Platforms {
				need[[2]string{string(u.Unit), p}] = true
			}
		} else {
			reuse[u.Unit] = true
		}
	}
	set := &ReleaseSet{
		Schema: SchemaVersion, TargetSHA: plan.TargetSHA, PlanDigest: plan.Digest, Evidence: ev,
		Scopes: plan.Scopes, Shims: plan.Shims, Report: Report{Findings: append([]Finding(nil), plan.Report.Findings...)},
	}
	for _, b := range builds {
		key := [2]string{string(b.Unit), b.Platform}
		if !need[key] {
			return nil, reject(CodeBadBuild, "unexpected or duplicate build %s/%s", b.Unit, b.Platform)
		}
		delete(need, key)
		if err := checkBuild(b, plan.TargetSHA, launcher); err != nil {
			return nil, err
		}
		set.Entries = append(set.Entries, b)
	}
	if len(need) > 0 {
		return nil, reject(CodeBadBuild, "missing %d required build(s)", len(need))
	}

	installed := map[[2]string]Artifact{}
	for _, e := range inv.Entries {
		installed[[2]string{string(e.Unit), e.Platform}] = e
	}
	retained := map[string]Artifact{}
	for _, e := range inv.Entries {
		if !reuse[e.Unit] && contains(plan.Platforms, e.Platform) {
			retained[e.Digest] = e // replaced predecessor
		}
	}
	set.Reused = sortedUnits(reuse)
	for _, u := range set.Reused {
		for _, p := range plan.Platforms {
			e, ok := installed[[2]string{string(u), p}]
			if !ok {
				if u == UnitGateway || u == UnitPoller {
					continue // not packaged for every platform
				}
				set.Report.add(SeverityBlocker, "reuse_missing", u, "unaffected unit has no installed entry for %s", p)
				continue
			}
			set.Entries = append(set.Entries, e)
		}
	}
	for _, e := range inv.Entries {
		if e.Unit == UnitHost && contains(inv.LiveHostDigests, e.Digest) {
			retained[e.Digest] = e
		}
	}
	for _, d := range inv.LiveHostDigests {
		if _, ok := retained[d]; !ok && !hasDigest(set.Entries, d) {
			set.Report.add(SeverityBlocker, "live_host_unretained", UnitHost, "live host %s has no inventory entry to retain", d)
		}
	}
	for _, r := range retained {
		set.Retained = append(set.Retained, r)
	}

	set.Reused = sortedUnits(reuse)
	set.HostSelectors = hostSelectors(set)
	set.RollbackAllowed = true
	compat(set, installed, plan.Platforms)

	sort.Slice(set.Entries, func(i, j int) bool { return entryLess(set.Entries[i], set.Entries[j]) })
	sort.Slice(set.Retained, func(i, j int) bool { return entryLess(set.Retained[i], set.Retained[j]) })
	if set.Report.Blocked() {
		return nil, reject(CodeBlocked, "compatibility check found blockers")
	}
	var err error
	if set.Digest, err = set.computeDigest(); err != nil {
		return nil, reject(CodeSource, "digest release set: %v", err)
	}
	return set, nil
}

func entryLess(a, b Artifact) bool {
	if a.Unit != b.Unit {
		return a.Unit < b.Unit
	}
	if a.Platform != b.Platform {
		return a.Platform < b.Platform
	}
	return a.Digest < b.Digest
}

func hasDigest(es []Artifact, d string) bool {
	for _, e := range es {
		if e.Digest == d {
			return true
		}
	}
	return false
}

func checkBuild(b Artifact, target string, launcher int) error {
	switch {
	case b.SourceSHA != target:
		return reject(CodeSubstitutedHead, "%s/%s built from %s, target is %s", b.Unit, b.Platform, b.SourceSHA, target)
	case !digestPattern.MatchString(b.Digest) || b.BuildID == "":
		return reject(CodeBadBuild, "%s/%s lacks a build id or valid digest", b.Unit, b.Platform)
	case b.CI == "" || b.Provenance == "":
		return reject(CodeMissingProvenance, "%s/%s lacks CI or provenance reference", b.Unit, b.Platform)
	case b.MinLauncher > launcher:
		return reject(CodeUnsupportedVersion, "%s/%s needs launcher %d, have %d", b.Unit, b.Platform, b.MinLauncher, launcher)
	}
	return nil
}

// hostSelectors proposes the host build for new sessions. It is data only.
func hostSelectors(set *ReleaseSet) []HostSelector {
	var out []HostSelector
	for _, e := range set.Entries {
		if e.Unit != UnitHost {
			continue
		}
		sel := HostSelector{Platform: e.Platform, NewSessions: e.Digest, Retained: []string{}}
		for _, r := range set.Retained {
			if r.Unit == UnitHost && r.Platform == e.Platform && r.Digest != e.Digest {
				sel.Retained = append(sel.Retained, r.Digest)
			}
		}
		sort.Strings(sel.Retained)
		out = append(out, sel)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Platform < out[j].Platform })
	return out
}

// compat checks the new set against what is installed and what is live.
func compat(set *ReleaseSet, installed map[[2]string]Artifact, platforms []string) {
	for _, p := range platforms {
		var newDaemon *Artifact
		for i := range set.Entries {
			if set.Entries[i].Unit == UnitDaemon && set.Entries[i].Platform == p {
				newDaemon = &set.Entries[i]
			}
		}
		if newDaemon == nil {
			continue
		}
		hosts := []Artifact{}
		for _, e := range set.Entries {
			if e.Unit == UnitHost && e.Platform == p {
				hosts = append(hosts, e)
			}
		}
		for _, r := range set.Retained {
			if r.Unit == UnitHost && r.Platform == p {
				hosts = append(hosts, r)
			}
		}
		for _, h := range hosts {
			if !intersects(newDaemon.HostProtocols, h.HostProtocols) {
				set.Report.add(SeverityBlocker, "no_common_host_protocol", UnitHost, "daemon and host %s share no protocol on %s", short(h.Digest), p)
			}
		}
		old, ok := installed[[2]string{string(UnitDaemon), p}]
		if !ok || old.Digest == newDaemon.Digest {
			continue
		}
		if !subset(old.PendingRecords, newDaemon.PendingRecords) {
			set.Report.add(SeverityBlocker, "pending_unreadable", UnitDaemon, "new daemon cannot read every pending record version of the installed one on %s", p)
		}
		if !rangeContains(newDaemon.SchemaRead, old.SchemaWrite) {
			set.Report.add(SeverityBlocker, "schema_unreadable", UnitDaemon, "new daemon reads schema %d-%d, installed writes %d-%d on %s", newDaemon.SchemaRead.Min, newDaemon.SchemaRead.Max, old.SchemaWrite.Min, old.SchemaWrite.Max, p)
		}
		if !rangeContains(old.SchemaRead, newDaemon.SchemaWrite) || !subset(newDaemon.PendingRecords, old.PendingRecords) {
			set.RollbackAllowed = false
			set.Report.add(SeverityWarning, "rollback_prohibited", UnitDaemon, "installed daemon cannot honor records the new daemon writes on %s; rollback needs forward repair", p)
		}
		if len(newDaemon.RecoveryTools) == 0 {
			set.Report.add(SeverityWarning, "no_recovery_tools", UnitDaemon, "new daemon lists no recovery tools on %s", p)
		}
	}
}

// rangeContains reports whether every version in inner lies inside outer.
func rangeContains(outer, inner Range) bool {
	return outer.Min <= inner.Min && inner.Max <= outer.Max
}

func short(d string) string {
	if len(d) > 15 {
		return d[:15]
	}
	return d
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}

func subset(a, b []int) bool {
	for _, x := range a {
		found := false
		for _, y := range b {
			if x == y {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Trusted is the independent record of CI-attested builds. It returns the
// complete manifest the CI recorded, including compatibility metadata. It must
// not be derived from the candidate or from any worker-writable location.
type Trusted interface {
	Attest(unit Unit, platform, sourceSHA string) (Artifact, bool)
}

// Verify checks a decoded release set against trusted evidence. A set that
// fails must be discarded; verification changes nothing.
func Verify(set *ReleaseSet, plan *Plan, ev Evidence, inv Inventory, tr Trusted, launcher int) error {
	if set == nil || set.Schema != SchemaVersion {
		return reject(CodeUnsupportedVersion, "release set schema is not %d", SchemaVersion)
	}
	if err := checkEvidence(set.TargetSHA, ev); err != nil {
		return err
	}
	if want, err := set.computeDigest(); err != nil || want != set.Digest {
		return reject(CodeTampered, "release set digest does not match its content")
	}
	if err := checkAgainstPlan(set, plan, inv); err != nil {
		return err
	}
	if set.Evidence != ev {
		return reject(CodeTampered, "release set evidence differs from trusted evidence")
	}
	if set.Report.Blocked() {
		return reject(CodeBlocked, "release set carries blockers")
	}
	for _, group := range [][]Artifact{set.Entries, set.Retained} {
		for _, e := range group {
			if !shaPattern.MatchString(e.SourceSHA) {
				return reject(CodeMissingProvenance, "%s/%s has no source sha", e.Unit, e.Platform)
			}
			if e.MinLauncher > launcher {
				return reject(CodeUnsupportedVersion, "%s/%s needs launcher %d, have %d", e.Unit, e.Platform, e.MinLauncher, launcher)
			}
			a, ok := tr.Attest(e.Unit, e.Platform, e.SourceSHA)
			if !ok || a.Provenance == "" || e.Provenance == "" {
				return reject(CodeMissingProvenance, "%s/%s has no trusted attestation", e.Unit, e.Platform)
			}
			// The whole manifest is compared, so compatibility metadata cannot
			// be edited independently of the attested build.
			if !reflect.DeepEqual(a, e) {
				return reject(CodeTampered, "%s/%s differs from its attestation", e.Unit, e.Platform)
			}
		}
	}
	// Re-derive everything else (reused and retained entries, host selectors,
	// rollback flag, report and compatibility findings) from trusted inputs
	// and require an exact match.
	var builds []Artifact
	rebuilt := map[Unit]bool{}
	for _, u := range plan.Units {
		rebuilt[u.Unit] = u.Action == ActionRebuild
	}
	for _, e := range set.Entries {
		if rebuilt[e.Unit] {
			builds = append(builds, e)
		}
	}
	want, err := Seal(plan, ev, inv, builds, launcher)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(want, set) {
		return reject(CodeTampered, "release set differs from the one derived from the trusted plan and inventory")
	}
	return nil
}

// checkAgainstPlan binds the set to a plan the caller trusts: the plan must
// be intact, be the one the set names, and the set must contain exactly the
// entries it implies, with nothing missing, duplicated or extra.
func checkAgainstPlan(set *ReleaseSet, plan *Plan, inv Inventory) error {
	if plan == nil || plan.Schema != SchemaVersion {
		return reject(CodeUnsupportedVersion, "a trusted plan is required")
	}
	if want, err := plan.computeDigest(); err != nil || want != plan.Digest {
		return reject(CodeTampered, "plan digest does not match its content")
	}
	if set.PlanDigest != plan.Digest || set.TargetSHA != plan.TargetSHA {
		return reject(CodeTampered, "release set is not for the trusted plan")
	}
	if plan.Report.Blocked() {
		return reject(CodeBlocked, "trusted plan has blockers")
	}
	if !reflect.DeepEqual(set.Scopes, plan.Scopes) || !reflect.DeepEqual(set.Shims, plan.Shims) {
		return reject(CodeTampered, "scopes or shims differ from the plan")
	}
	installed := map[[2]string]Artifact{}
	for _, e := range inv.Entries {
		installed[[2]string{string(e.Unit), e.Platform}] = e
	}
	got := map[[2]string]Artifact{}
	for _, e := range set.Entries {
		k := [2]string{string(e.Unit), e.Platform}
		if _, dup := got[k]; dup {
			return reject(CodeTampered, "duplicate entry %s/%s", e.Unit, e.Platform)
		}
		got[k] = e
	}
	for _, u := range plan.Units {
		for _, p := range plan.Platforms {
			k := [2]string{string(u.Unit), p}
			e, have := got[k]
			delete(got, k)
			in, wasInstalled := installed[k]
			switch {
			case u.Action == ActionRebuild && !have:
				return reject(CodeTampered, "missing rebuilt entry %s/%s", u.Unit, p)
			case u.Action == ActionRebuild && e.SourceSHA != plan.TargetSHA:
				return reject(CodeSubstitutedHead, "%s/%s is from %s, not the selected %s", u.Unit, p, e.SourceSHA, plan.TargetSHA)
			case u.Action == ActionReuse && have && (!wasInstalled || !reflect.DeepEqual(in, e)):
				return reject(CodeSubstitutedHead, "%s/%s is not the installed entry the plan reuses", u.Unit, p)
			case u.Action == ActionReuse && !have && wasInstalled:
				return reject(CodeTampered, "missing reused entry %s/%s", u.Unit, p)
			}
		}
	}
	if len(got) > 0 {
		return reject(CodeTampered, "%d entry(ies) not in the plan", len(got))
	}
	seen := map[string]bool{}
	for _, r := range set.Retained {
		if !inventoryHas(inv, r) {
			return reject(CodeTampered, "retained %s/%s is not an installed entry", r.Unit, r.Platform)
		}
		if seen[r.Digest] {
			return reject(CodeTampered, "duplicate retained entry %s", r.Digest)
		}
		seen[r.Digest] = true
	}
	return nil
}

func inventoryHas(inv Inventory, a Artifact) bool {
	for _, e := range inv.Entries {
		if reflect.DeepEqual(e, a) {
			return true
		}
	}
	return false
}

// Encode returns the canonical JSON of the set.
func Encode(set *ReleaseSet) ([]byte, error) {
	raw, err := json.Marshal(set)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// Decode reads a release set strictly: unknown fields and a schema other than
// SchemaVersion are rejected.
func Decode(data []byte) (*ReleaseSet, error) {
	var probe struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, reject(CodeTampered, "not a release set: %v", err)
	}
	if probe.Schema != SchemaVersion {
		return nil, reject(CodeUnsupportedVersion, "release set schema %d is not supported", probe.Schema)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var set ReleaseSet
	if err := dec.Decode(&set); err != nil {
		return nil, reject(CodeTampered, "malformed release set: %v", err)
	}
	return &set, nil
}
