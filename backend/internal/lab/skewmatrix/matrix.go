package skewmatrix

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var (
	// ErrInvalid rejects a malformed release set or platform claim.
	ErrInvalid = errors.New("skewmatrix: invalid input")
	// ErrMismatchedCandidate means the candidate matrix is not the one the
	// trusted source pinned.
	ErrMismatchedCandidate = errors.New("skewmatrix: candidate does not match the pinned release set")
	// ErrNotCertified means recorded outcomes are missing, unexpected or wrong.
	ErrNotCertified = errors.New("skewmatrix: matrix is not certifiable")
	// ErrCorrupt means the stored certified matrix cannot be trusted.
	ErrCorrupt = errors.New("skewmatrix: certified matrix is corrupt")
)

// Reader is what a release can read and honor. Zero means unknown.
type Reader struct {
	SchemaMax     int
	EffectMax     int // highest pending-effect version it can resume
	PlanFormatMax int
}

// Emits is the highest versions a release writes into state. It is distinct
// from Reader: a release may read more than it writes. Zero means unknown.
type Emits struct {
	Schema     int
	Effect     int
	PlanFormat int
}

// Release is one real artifact: its digest, platform and generation.
type Release struct {
	Name       string
	Digest     string
	Platform   string
	Generation int // released generation; N is the highest on a platform
	// Legacy marks an older release the owner explicitly retains as a live
	// cohort. Without it, anything beyond N-1 is unsupported.
	Legacy bool
	Reader Reader
	Emits  Emits
}

// Scenario names one accepted behavior that must have a recorded outcome.
type Scenario string

// The scenarios of the acceptance list.
const (
	ScenarioHostProtocol   Scenario = "controller_host"
	ScenarioClientAPI      Scenario = "client_api"
	ScenarioCLI            Scenario = "cli"
	ScenarioStream         Scenario = "sse_ws"
	ScenarioMobile         Scenario = "mobile"
	ScenarioGatewayDenied  Scenario = "gateway_denied_methods"
	ScenarioDesktopUpdate  Scenario = "desktop_quit_update"
	ScenarioPendingRecords Scenario = "mixed_pending_records"
	ScenarioBackupRestore  Scenario = "backup_restore"
	ScenarioBackfill       Scenario = "interrupted_backfill"
)

// scenarios is every scenario each pair is checked under, in a stable order.
// It is private so a caller cannot shrink the required set.
var scenarios = []Scenario{
	ScenarioHostProtocol, ScenarioClientAPI, ScenarioCLI, ScenarioStream,
	ScenarioMobile, ScenarioGatewayDenied, ScenarioDesktopUpdate,
	ScenarioPendingRecords, ScenarioBackupRestore, ScenarioBackfill,
}

// Scenarios returns a copy of the canonical acceptance list.
func Scenarios() []Scenario { return append([]Scenario(nil), scenarios...) }

func isData(s Scenario) bool {
	return s == ScenarioPendingRecords || s == ScenarioBackupRestore || s == ScenarioBackfill
}

// Result is a recorded or expected outcome.
type Result string

const (
	// Accepted means the pair works and the behavior was verified.
	Accepted Result = "accepted"
	// Rejected means the pair is refused cleanly with nothing changed.
	Rejected Result = "rejected"
)

// Cell is one required outcome: a scenario for an ordered pair on a platform.
// For the data scenarios Actor wrote the state and Peer must read it. For the
// others Actor is the client or controller and Peer the server or host.
type Cell struct {
	Scenario Scenario
	Platform string
	Actor    string // release digest
	Peer     string // release digest
	Expected Result
	Reason   string
}

// ID is the stable identity of the cell.
func (c Cell) ID() string {
	return strings.Join([]string{string(c.Scenario), c.Platform, c.Actor, c.Peer}, "|")
}

// Matrix is the full set of required cells for a release set.
type Matrix struct {
	Platforms []string
	Releases  []Release
	Cells     []Cell
	Digest    string // digest of the release set and every expected cell
}

// CanReadDowngrade reports whether reader can honor state written by writer,
// and why not. Unknown (zero) capability never passes.
func CanReadDowngrade(writer, reader Release) (bool, string) {
	var why []string
	if reader.Reader.SchemaMax <= 0 || reader.Reader.EffectMax <= 0 || reader.Reader.PlanFormatMax <= 0 {
		return false, "reader capability unknown"
	}
	if writer.Emits.Schema <= 0 || writer.Emits.Effect <= 0 || writer.Emits.PlanFormat <= 0 {
		return false, "writer emitted versions unknown"
	}
	if reader.Reader.SchemaMax < writer.Emits.Schema {
		why = append(why, "schema newer than reader")
	}
	if reader.Reader.EffectMax < writer.Emits.Effect {
		why = append(why, "pending effect newer than reader")
	}
	if reader.Reader.PlanFormatMax < writer.Emits.PlanFormat {
		why = append(why, "plan format newer than reader")
	}
	if len(why) > 0 {
		return false, strings.Join(why, "; ")
	}
	return true, ""
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// Expect is the expected outcome of a scenario for an ordered pair. There is
// no override: the answer depends only on the declared facts.
func Expect(s Scenario, actor, peer Release) (Result, string) {
	if actor.Platform != peer.Platform {
		return Rejected, "cross-platform pair is not claimed"
	}
	if actor.Digest == peer.Digest {
		return Accepted, "same release"
	}
	older := actor
	if peer.Generation < actor.Generation {
		older = peer
	}
	if d := abs(actor.Generation - peer.Generation); d > 1 && !older.Legacy {
		return Rejected, "unsupported generation distance"
	}
	if isData(s) && actor.Generation > peer.Generation {
		if ok, why := CanReadDowngrade(actor, peer); !ok {
			return Rejected, "unsafe downgrade: " + why
		}
	}
	return Accepted, "supported pair"
}

// Build derives the matrix for the releases and the claimed platforms. Every
// claimed platform needs at least one release, every release must be on a
// claimed platform, and digests must be unique and non-empty.
func Build(releases []Release, claimed []string) (Matrix, error) {
	if len(claimed) == 0 || len(releases) == 0 {
		return Matrix{}, fmt.Errorf("%w: no platforms or releases", ErrInvalid)
	}
	plats := append([]string(nil), claimed...)
	sort.Strings(plats)
	claimedSet := map[string]bool{}
	for _, p := range plats {
		if p == "" || claimedSet[p] {
			return Matrix{}, fmt.Errorf("%w: empty or duplicate platform", ErrInvalid)
		}
		claimedSet[p] = true
	}
	seen := map[string]bool{}
	byPlat := map[string][]Release{}
	for _, r := range releases {
		if r.Digest == "" || seen[r.Digest] {
			return Matrix{}, fmt.Errorf("%w: empty or duplicate digest %q", ErrInvalid, r.Digest)
		}
		if !claimedSet[r.Platform] {
			return Matrix{}, fmt.Errorf("%w: release %s is on unclaimed platform %q", ErrInvalid, r.Digest, r.Platform)
		}
		if r.Generation <= 0 {
			return Matrix{}, fmt.Errorf("%w: release %s has no generation", ErrInvalid, r.Digest)
		}
		seen[r.Digest] = true
		byPlat[r.Platform] = append(byPlat[r.Platform], r)
	}
	m := Matrix{Platforms: plats}
	for _, p := range plats {
		rs := byPlat[p]
		if len(rs) == 0 {
			return Matrix{}, fmt.Errorf("%w: claimed platform %q has no release", ErrInvalid, p)
		}
		sort.Slice(rs, func(i, j int) bool { return rs[i].Digest < rs[j].Digest })
		m.Releases = append(m.Releases, rs...)
		for _, a := range rs {
			for _, b := range rs {
				if a.Digest == b.Digest {
					continue
				}
				for _, s := range scenarios {
					res, why := Expect(s, a, b)
					m.Cells = append(m.Cells, Cell{Scenario: s, Platform: p, Actor: a.Digest, Peer: b.Digest, Expected: res, Reason: why})
				}
			}
		}
	}
	m.Digest = digest(m)
	return m, nil
}

func digest(m Matrix) string {
	h := sha256.New()
	for _, p := range m.Platforms {
		_, _ = fmt.Fprintf(h, "P|%s\n", p)
	}
	for _, r := range m.Releases {
		_, _ = fmt.Fprintf(h, "R|%s|%s|%s|%d|%t|%d|%d|%d|%d|%d|%d\n", r.Name, r.Digest, r.Platform, r.Generation, r.Legacy,
			r.Reader.SchemaMax, r.Reader.EffectMax, r.Reader.PlanFormatMax,
			r.Emits.Schema, r.Emits.Effect, r.Emits.PlanFormat)
	}
	for _, c := range m.Cells {
		_, _ = fmt.Fprintf(h, "C|%s|%s\n", c.ID(), c.Expected)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// wellFormed reports whether m is exactly what Build derives from its own
// releases and platforms, so no field (platforms, cells, scenarios) can be
// edited without detection.
func wellFormed(m Matrix) bool {
	want, err := Build(m.Releases, m.Platforms)
	if err != nil || want.Digest != m.Digest || len(want.Cells) != len(m.Cells) {
		return false
	}
	for i := range want.Cells {
		if want.Cells[i] != m.Cells[i] {
			return false
		}
	}
	return true
}
