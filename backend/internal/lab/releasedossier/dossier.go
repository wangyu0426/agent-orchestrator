package releasedossier

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/soakqual"
)

var (
	// ErrInvalid rejects malformed input.
	ErrInvalid = errors.New("releasedossier: invalid input")
	// ErrNotAcceptable means the dossier has blockers and cannot be accepted.
	ErrNotAcceptable = errors.New("releasedossier: dossier has blockers")
	// ErrRequalify means an input changed since the dossier was built.
	ErrRequalify = errors.New("releasedossier: input changed, requalification required")
	// ErrNotOwner means the decision was not made by a trusted owner.
	ErrNotOwner = errors.New("releasedossier: decision is not an attested owner record")
	// ErrScope means the decided scope does not match the dossier.
	ErrScope = errors.New("releasedossier: decided scope does not match the dossier")
	// ErrExists means a decision for this dossier was already recorded.
	ErrExists = errors.New("releasedossier: decision already recorded")
	// ErrCorrupt means a stored file does not match its digest.
	ErrCorrupt = errors.New("releasedossier: stored record is corrupt")
)

// Gate is one recorded gate result with its evidence digest.
type Gate struct {
	Name     string
	Passed   bool
	Evidence string // digest or reference of the recorded result
}

// Artifact is one entry of the release set under decision.
type Artifact struct {
	Unit      string
	Digest    string
	Signature string // verified signature reference; empty means unsigned
}

// Exception is a requested packaging, service or compatibility exception.
// It is approved only by a human record named in ApprovalRef.
type Exception struct {
	ID          string
	Description string
	ApprovalRef string
}

// Risk is a remaining risk carried into the decision.
type Risk struct {
	ID, Description string
}

// Drill is the operator recovery drill record.
type Drill struct {
	Performed bool
	Passed    bool
	Evidence  string
}

// Input is everything recorded for one release candidate.
type Input struct {
	ID         string
	Revision   string   // source revision of the candidate
	Scope      []string // approved delivery scope: tuples the owner may accept
	Artifacts  []Artifact
	Packet     soakqual.Packet
	Gates      []Gate
	Risks      []Risk
	Exceptions []Exception
	Drill      Drill
}

// Trusted holds inputs obtained independently of the candidate.
type Trusted struct {
	Revision  string
	Artifacts map[string]string // unit -> expected digest
	// PacketDigest is the digest of the recorded soak packet, obtained from
	// the independently stored packet, never from the candidate.
	PacketDigest string
	// Signatures maps unit to the signing reference verified by the trusted
	// signing records.
	Signatures map[string]string
	// Gates maps each required gate name to its result in the trusted result
	// store. The candidate's outcome and evidence must equal it, and a trusted
	// failed result can never clear a blocker.
	Gates map[string]Gate
	// Drill is the trusted record of the operator recovery drill.
	Drill Drill
	// Exceptions maps exception ID to the approval reference recorded
	// independently of the candidate. An exception passes only when its
	// reference matches.
	Exceptions map[string]string
	// Owners maps an owner attestation reference, recorded by the owner
	// outside the candidate and automation, to the identity that made it.
	Owners map[string]string
}

// Dossier is the immutable release dossier. It carries no approval.
type Dossier struct {
	ID         string
	Revision   string
	Scope      []string
	Artifacts  []Artifact
	Packet     soakqual.Packet
	Gates      []Gate
	Risks      []Risk
	Exceptions []Exception
	Drill      Drill
	Blockers   []string // empty means no blocker was found
	Digest     string
}

// Ready reports that reconciliation found no blocker. It is not approval.
func (d Dossier) Ready() bool { return len(d.Blockers) == 0 }

// Build assembles the dossier and reconciles it against the trusted inputs.
// Blockers are recorded, never hidden; the dossier is returned either way.
func Build(in Input, t Trusted) (Dossier, error) {
	if in.ID == "" || in.Revision == "" || len(in.Scope) == 0 || len(in.Artifacts) == 0 {
		return Dossier{}, fmt.Errorf("%w: id, revision, scope and artifacts are required", ErrInvalid)
	}
	d := Dossier{
		ID: in.ID, Revision: in.Revision, Packet: in.Packet, Drill: in.Drill,
		Scope:      sorted(in.Scope),
		Artifacts:  append([]Artifact(nil), in.Artifacts...),
		Gates:      append([]Gate(nil), in.Gates...),
		Risks:      append([]Risk(nil), in.Risks...),
		Exceptions: append([]Exception(nil), in.Exceptions...),
	}
	sort.Slice(d.Artifacts, func(i, j int) bool { return d.Artifacts[i].Unit < d.Artifacts[j].Unit })
	sort.Slice(d.Gates, func(i, j int) bool { return d.Gates[i].Name < d.Gates[j].Name })
	sort.Slice(d.Risks, func(i, j int) bool { return d.Risks[i].ID < d.Risks[j].ID })
	sort.Slice(d.Exceptions, func(i, j int) bool { return d.Exceptions[i].ID < d.Exceptions[j].ID })
	d.Blockers = Reconcile(d, t)
	d.Digest = digest(d)
	return d, nil
}

// Reconcile independently recomputes every blocker for the dossier against
// the trusted inputs. The result is sorted and empty only when nothing blocks.
func Reconcile(d Dossier, t Trusted) []string {
	var b []string
	add := func(f string, a ...any) { b = append(b, fmt.Sprintf(f, a...)) }

	if t.Revision == "" || d.Revision != t.Revision {
		add("revision %q does not match trusted revision %q", d.Revision, t.Revision)
	}
	if !d.Packet.Verify() {
		add("soak packet fails its digest")
	}
	if t.PacketDigest == "" || d.Packet.Digest != t.PacketDigest {
		add("soak packet is not the trusted recorded packet")
	}

	units := map[string]bool{}
	for _, a := range d.Artifacts {
		if units[a.Unit] {
			add("duplicate artifact %q", a.Unit)
		}
		units[a.Unit] = true
		want, ok := t.Artifacts[a.Unit]
		switch {
		case !ok:
			add("artifact %q is not in the trusted set", a.Unit)
		case want != a.Digest:
			add("artifact %q digest differs from the trusted digest", a.Unit)
		}
		if a.Signature == "" || t.Signatures[a.Unit] != a.Signature {
			add("artifact %q has no trusted verified signature", a.Unit)
		}
	}
	for u := range t.Artifacts {
		if !units[u] {
			add("trusted artifact %q is missing from the dossier", u)
		}
	}
	// The packet must have tested exactly the dossier's artifact digests:
	// unique, equal sets. Duplicates cannot stand in for an omitted artifact.
	if !slices.Equal(uniqueSorted(d.Packet.Artifacts), uniqueSorted(artifactDigests(d))) ||
		len(uniqueSorted(d.Packet.Artifacts)) != len(d.Packet.Artifacts) ||
		len(uniqueSorted(artifactDigests(d))) != len(d.Artifacts) {
		add("soak packet artifact set differs from the dossier")
	}

	status := map[string]soakqual.Status{}
	for _, v := range d.Packet.Verdicts {
		status[v.Tuple] = v.Status
	}
	for _, s := range d.Scope {
		if status[s] != soakqual.Supported {
			add("scope tuple %q is not Supported in the soak packet", s)
		}
	}

	gates := map[string]Gate{}
	for _, g := range d.Gates {
		if _, dup := gates[g.Name]; dup {
			add("duplicate gate %q", g.Name)
		}
		gates[g.Name] = g
		if !g.Passed || g.Evidence == "" {
			add("gate %q failed or has no evidence", g.Name)
		}
	}
	for name, ev := range t.Gates {
		g, ok := gates[name]
		switch {
		case !ok:
			add("required gate %q has no recorded result", name)
		case !ev.Passed || ev.Evidence == "" || g != ev.withName(name):
			add("gate %q result does not match a trusted passing record", name)
		}
	}

	for _, e := range d.Exceptions {
		if e.ApprovalRef == "" || t.Exceptions[e.ID] != e.ApprovalRef {
			add("exception %q has no trusted human approval", e.ID)
		}
	}
	if !d.Drill.Performed || !d.Drill.Passed || d.Drill.Evidence == "" || d.Drill != t.Drill {
		add("operator recovery drill missing, failed or not matching the trusted record")
	}
	sort.Strings(b)
	return b
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func digest(d Dossier) string {
	d.Digest = ""
	b, _ := json.Marshal(d)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Verify reports whether the dossier still matches its digest.
func (d Dossier) Verify() bool { return d.Digest != "" && d.Digest == digest(d) }

func uniqueSorted(s []string) []string {
	out := sorted(s)
	return slices.Compact(out)
}

func (g Gate) withName(n string) Gate { g.Name = n; return g }
