package rehearse

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
)

// Component is one independently replaceable unit.
type Component string

// The four units a rehearsal replaces, one at a time.
const (
	Controller Component = "controller"
	Selector   Component = "selector"
	Poller     Component = "poller"
	Gateway    Component = "gateway"
)

// Components lists every unit in a stable order.
var Components = []Component{Controller, Selector, Poller, Gateway}

// Phase is what an active session is doing when a component is swapped.
type Phase string

// Session phases exercised by the rehearsal.
const (
	ToolUse      Phase = "tool_use"
	PendingInput Phase = "pending_input"
	CIFailure    Phase = "ci_failure"
	Review       Phase = "review"
)

// Phases lists every phase in a stable order.
var Phases = []Phase{ToolUse, PendingInput, CIFailure, Review}

// Root is one configured root issue with its owner-approved manifest hash.
type Root struct {
	Number       int    `json:"number"`
	Body         string `json:"body"`
	ApprovedHash string `json:"approvedHash"`
}

// Session is one live worker bound to an issue.
type Session struct {
	ID       string   `json:"id"`
	Issue    int      `json:"issue"`
	Identity string   `json:"identity"` // exact build/agent identity
	Dirty    string   `json:"dirty"`    // digest of uncommitted edits
	Grants   []string `json:"grants"`
	Pending  string   `json:"pending"` // unresolved interaction id, if any
}

// Combo is one supported release for each component.
type Combo map[Component]string

// Fixture is the immutable rehearsal input.
type Fixture struct {
	Roots     []Root    `json:"roots"`
	Humans    []string  `json:"humans"`    // the only accounts allowed to merge
	Active    Session   `json:"active"`    // produces the candidate
	Others    []Session `json:"others"`    // sessions on independent tasks
	Current   Combo     `json:"current"`   // release per component before the update
	Supported []Combo   `json:"supported"` // every combination qualified to run
}

// Digest is the fixture's content hash. Equal fixtures give equal digests.
func (f Fixture) Digest() string {
	b, _ := json.Marshal(f)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Manifest builds a root body for nodes (issue -> prerequisites).
func Manifest(nodes map[int][]int) string {
	var sb strings.Builder
	sb.WriteString(dagmanifest.BeginMarker + "\n```yaml\nschema: ao-dag/v1\nnodes:\n")
	keys := make([]int, 0, len(nodes))
	for k := range nodes {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		deps := make([]string, 0, len(nodes[k]))
		for _, d := range nodes[k] {
			deps = append(deps, fmt.Sprint(d))
		}
		fmt.Fprintf(&sb, "  %d: [%s]\n", k, strings.Join(deps, ", "))
	}
	sb.WriteString("```\n" + dagmanifest.EndMarker)
	return sb.String()
}

// approve returns the manifest hash the owner would approve for body.
func approve(root int, body string) string {
	m, err := dagmanifest.Extract(body, root)
	if err != nil {
		return ""
	}
	return m.Hash()
}

// DefaultFixture is the standard rehearsal: root 100 has an independent task
// (101) and a merge-gated chain 102 -> 103; root 200 is a second concurrent
// root with 201; root 300 is invalid (cycle) and must release nothing. The
// active task is 102, which produces the candidate.
func DefaultFixture() Fixture {
	r100 := Manifest(map[int][]int{101: {}, 102: {}, 103: {102}})
	r200 := Manifest(map[int][]int{201: {}})
	r300 := Manifest(map[int][]int{301: {302}, 302: {301}})
	rel := func(v string) Combo {
		return Combo{Controller: v, Selector: v, Poller: v, Gateway: v}
	}
	mixed := func(c Component, v string) Combo {
		x := rel("v1")
		x[c] = v
		return x
	}
	f := Fixture{
		Roots: []Root{
			{100, r100, approve(100, r100)},
			{200, r200, approve(200, r200)},
			{300, r300, "unapproved"},
		},
		Humans: []string{"owner"},
		Active: Session{ID: "s-102", Issue: 102, Identity: "agent=codex build=b1",
			Dirty: "dirty-102", Grants: []string{"repo:write", "tracker:read"}},
		Others: []Session{
			{ID: "s-101", Issue: 101, Identity: "agent=claude build=b2", Dirty: "dirty-101", Grants: []string{"repo:write"}},
			{ID: "s-201", Issue: 201, Identity: "agent=codex build=b3", Dirty: "dirty-201", Grants: []string{"repo:write"}},
		},
		Current:   rel("v1"),
		Supported: []Combo{rel("v1"), rel("v2")},
	}
	// One-at-a-time mixed cohorts are supported except a v2 poller on a v1
	// controller, which the rehearsal must quarantine.
	for _, c := range []Component{Controller, Selector, Gateway} {
		f.Supported = append(f.Supported, mixed(c, "v2"))
	}
	return f
}
