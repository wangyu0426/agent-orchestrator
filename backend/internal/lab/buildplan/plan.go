package buildplan

import "sort"

// Request is everything NewPlan needs. Nothing in it is modified.
type Request struct {
	// TargetSHA is the explicitly selected full commit. It need not be the
	// newest; the planner never looks for a newer head.
	TargetSHA string
	// Evidence is trusted CI evidence and must be for exactly TargetSHA.
	Evidence  Evidence
	Inventory Inventory
	Source    Source
	Platforms []string
	// Defs and Global default to DefaultUnitDefs and DefaultGlobalInputs.
	Defs   []UnitDef
	Global []string
}

func checkEvidence(sha string, ev Evidence) error {
	if !shaPattern.MatchString(sha) {
		return reject(CodeBadTarget, "target %q is not a full commit sha", sha)
	}
	if ev.SHA == "" {
		return reject(CodeNoEvidence, "no CI evidence for %s", sha)
	}
	if ev.SHA != sha {
		return reject(CodeSubstitutedHead, "evidence is for %s, target is %s", ev.SHA, sha)
	}
	if !ev.Green {
		return reject(CodeNoEvidence, "CI for %s is not green", sha)
	}
	if ev.CI == "" || ev.Provenance == "" {
		return reject(CodeMissingProvenance, "evidence for %s lacks CI or provenance reference", sha)
	}
	return nil
}

// NewPlan computes the read-only plan. Hard rejections return an *Error;
// everything else that holds the switch is a blocker in Plan.Report.
func NewPlan(req Request) (*Plan, error) {
	if err := checkEvidence(req.TargetSHA, req.Evidence); err != nil {
		return nil, err
	}
	if req.Source == nil || len(req.Platforms) == 0 {
		return nil, reject(CodeSource, "source and platforms are required")
	}
	defs, global := req.Defs, req.Global
	if defs == nil {
		defs = DefaultUnitDefs()
	}
	if global == nil {
		global = DefaultGlobalInputs()
	}

	target, err := req.Source.Tree(req.TargetSHA)
	if err != nil {
		return nil, err
	}
	targetFiles, err := target.Files()
	if err != nil {
		return nil, err
	}
	targetGraph, err := loadGraph(target, targetFiles)
	if err != nil {
		return nil, err
	}

	plan := &Plan{Schema: SchemaVersion, TargetSHA: req.TargetSHA, Platforms: sortedCopy(req.Platforms)}
	installed := map[Unit][]Artifact{}
	for _, e := range req.Inventory.Entries {
		installed[e.Unit] = append(installed[e.Unit], e)
		checkInstalled(&plan.Report, e)
	}

	reasons := map[Unit]map[string]bool{}
	mark := func(u Unit, why string) {
		if reasons[u] == nil {
			reasons[u] = map[string]bool{}
		}
		reasons[u][why] = true
	}
	baseSHAs := map[Unit]string{}

	// Units are compared against the source of their own installed digest.
	bySHA := map[string][]Unit{}
	for _, d := range defs {
		insts, ok := installed[d.Unit]
		if !ok {
			mark(d.Unit, "not installed")
			plan.Report.add(SeverityWarning, "not_installed", d.Unit, "no installed entry; the unit is built fresh")
			continue
		}
		// Every platform's installed source is compared, not just one.
		distinct := map[string]bool{}
		for _, inst := range insts {
			if baseSHAs[d.Unit] == "" || inst.SourceSHA < baseSHAs[d.Unit] {
				baseSHAs[d.Unit] = inst.SourceSHA
			}
			if !shaPattern.MatchString(inst.SourceSHA) {
				mark(d.Unit, "installed source unknown")
				plan.Report.add(SeverityBlocker, "unknown_installed_source", d.Unit, "installed %s entry has no valid source sha", inst.Platform)
				continue
			}
			if !distinct[inst.SourceSHA] {
				distinct[inst.SourceSHA] = true
				bySHA[inst.SourceSHA] = append(bySHA[inst.SourceSHA], d.Unit)
			}
		}
		if len(distinct) > 1 {
			plan.Report.add(SeverityWarning, "mixed_source_revisions", d.Unit, "installed platforms come from %d different revisions; each was compared", len(distinct))
		}
	}
	shas := make([]string, 0, len(bySHA))
	for s := range bySHA {
		shas = append(shas, s)
	}
	sort.Strings(shas)
	for _, sha := range shas {
		base, err := req.Source.Tree(sha)
		if err != nil {
			return nil, err
		}
		baseFiles, err := base.Files()
		if err != nil {
			return nil, err
		}
		baseGraph, err := loadGraph(base, baseFiles)
		if err != nil {
			return nil, err
		}
		cls, absent, err := newClassifier(defs, global, []graph{baseGraph, targetGraph})
		if err != nil {
			return nil, err
		}
		for _, u := range absent {
			if contains(unitStrings(bySHA[sha]), string(u)) {
				mark(u, "root package absent from installed source")
			}
		}
		for _, p := range changedPaths(baseFiles, targetFiles) {
			units, known := cls.classify(p)
			if !known {
				// Unknown impact expands to every unit sharing this base.
				plan.Report.add(SeverityBlocker, "unclassified_input", "", "changed path %s is not classified by any unit; all units assumed affected", p)
				for _, u := range bySHA[sha] {
					mark(u, "unclassified: "+p)
				}
				continue
			}
			for _, u := range sortedUnits(units) {
				if contains(unitStrings(bySHA[sha]), string(u)) {
					mark(u, p)
				}
			}
		}
	}

	// Units bundled into another make that unit affected too.
	for changed := true; changed; {
		changed = false
		for _, d := range defs {
			for _, dep := range d.DependsOn {
				if len(reasons[dep]) > 0 && len(reasons[d.Unit]) == 0 {
					mark(d.Unit, "bundles "+string(dep))
					changed = true
				}
			}
		}
	}

	for _, d := range defs {
		up := UnitPlan{Unit: d.Unit, BaseSHA: baseSHAs[d.Unit], Action: ActionReuse}
		if len(reasons[d.Unit]) > 0 {
			up.Action = ActionRebuild
			for r := range reasons[d.Unit] {
				up.Reasons = append(up.Reasons, r)
			}
			sort.Strings(up.Reasons)
		}
		plan.Units = append(plan.Units, up)
	}
	sort.Slice(plan.Units, func(i, j int) bool { return plan.Units[i].Unit < plan.Units[j].Unit })

	plan.Scopes = append([]ScopeDecl(nil), req.Inventory.Scopes...)
	plan.Shims = append([]Shim(nil), req.Inventory.Shims...)
	sort.Slice(plan.Scopes, func(i, j int) bool { return plan.Scopes[i].Tree < plan.Scopes[j].Tree })
	sort.Slice(plan.Shims, func(i, j int) bool { return plan.Shims[i].Name < plan.Shims[j].Name })
	checkScopes(&plan.Report, plan.Units, plan.Scopes)
	for _, s := range plan.Shims {
		if _, ok := installed[s.Unit]; !ok || !digestPattern.MatchString(s.Digest) {
			plan.Report.add(SeverityBlocker, "bad_shim", s.Unit, "retained shim %s has no installed unit or valid digest", s.Name)
		}
	}
	for _, d := range req.Inventory.LiveHostDigests {
		if !digestPattern.MatchString(d) {
			plan.Report.add(SeverityBlocker, "bad_live_host", UnitHost, "live host digest %q is invalid", d)
		}
	}
	sort.SliceStable(plan.Report.Findings, func(i, j int) bool {
		a, b := plan.Report.Findings[i], plan.Report.Findings[j]
		if a.Code != b.Code {
			return a.Code < b.Code
		}
		return a.Detail < b.Detail
	})
	plan.Digest, err = plan.computeDigest()
	if err != nil {
		return nil, reject(CodeSource, "digest plan: %v", err)
	}
	return plan, nil
}

func checkInstalled(r *Report, e Artifact) {
	switch {
	case !digestPattern.MatchString(e.Digest):
		r.add(SeverityBlocker, "installed_digest_missing", e.Unit, "installed %s entry has no valid digest", e.Platform)
	case e.Provenance == "":
		r.add(SeverityBlocker, "installed_provenance_missing", e.Unit, "installed %s entry has no provenance reference", e.Platform)
	}
}

// checkScopes enforces that the daemon's stop scope cannot reach established
// hosts, and that every affected unit has a declared scope.
func checkScopes(r *Report, units []UnitPlan, scopes []ScopeDecl) {
	byUnit := map[Unit][]ScopeDecl{}
	for _, s := range scopes {
		byUnit[s.Unit] = append(byUnit[s.Unit], s)
	}
	for _, u := range units {
		if u.Action == ActionRebuild && u.Unit != UnitDesktop && u.Unit != UnitCLI && len(byUnit[u.Unit]) == 0 {
			r.add(SeverityBlocker, "scope_undeclared", u.Unit, "no supervisor scope declared for an affected unit")
		}
	}
	for _, d := range byUnit[UnitDaemon] {
		for _, h := range byUnit[UnitHost] {
			if d.Scope == h.Scope {
				r.add(SeverityBlocker, "shared_scope", UnitHost, "host tree %s shares scope %s with the daemon; stopping the daemon would stop live hosts", h.Tree, h.Scope)
			}
		}
		if len(byUnit[UnitHost]) > 0 && !containsUnit(d.StopExclude, UnitHost) {
			r.add(SeverityBlocker, "stop_reaches_hosts", UnitDaemon, "daemon tree %s does not exclude hosts from its stop scope", d.Tree)
		}
	}
}

func containsUnit(s []Unit, u Unit) bool {
	for _, x := range s {
		if x == u {
			return true
		}
	}
	return false
}

func unitStrings(us []Unit) []string {
	out := make([]string, len(us))
	for i, u := range us {
		out[i] = string(u)
	}
	return out
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func changedPaths(base, target map[string]string) []string {
	var out []string
	for p, id := range target {
		if bid, ok := base[p]; !ok || bid != id {
			out = append(out, p)
		}
	}
	for p := range base {
		if _, ok := target[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
