package switchexec

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrInvalidPlan rejects a malformed or unsafe plan.
	ErrInvalidPlan = errors.New("switchexec: invalid plan")
	// ErrUnsafeStopScope rejects a stop that could reach a host tree or any
	// unit the plan does not name.
	ErrUnsafeStopScope = errors.New("switchexec: unsafe service stop scope")
	// ErrNotApproved means the approval is missing, forged, self-issued or for
	// another plan.
	ErrNotApproved = errors.New("switchexec: plan is not approved")
	// ErrExpired means the plan's validity window has passed.
	ErrExpired = errors.New("switchexec: plan expired")
	// ErrStaleEvidence means backup or drain evidence is old, changed or not
	// quiescent.
	ErrStaleEvidence = errors.New("switchexec: evidence is stale or does not match")
	// ErrBusy means another executor holds the lock.
	ErrBusy = errors.New("switchexec: another executor holds the lock")
	// ErrDormant means the executor is installed but not activated.
	ErrDormant = errors.New("switchexec: executor is dormant")
	// ErrMismatch means the installed or running set differs from the plan.
	// Nothing was changed.
	ErrMismatch = errors.New("switchexec: installed set does not match the plan")
	// ErrPlanUsed means the plan already has a journal. Plans never resume.
	ErrPlanUsed = errors.New("switchexec: plan already has a journal")
	// ErrCrashed is returned by an injected crash.
	ErrCrashed = errors.New("switchexec: crashed")
)

// UnitKind is the typed role of a restartable unit.
type UnitKind string

// Unit kinds. The new-host selector is not a unit: it is the pointer swap.
const (
	KindController UnitKind = "controller"
	KindPoller     UnitKind = "poller"
	KindGateway    UnitKind = "gateway"
)

var (
	idPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	releasePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	digestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	unitPattern    = regexp.MustCompile(`^ao-(controller|poller|gateway)[A-Za-z0-9_.-]{0,48}\.service$`)
)

// Unit is one restartable service the plan may stop and start.
type Unit struct {
	Kind       UnitKind `json:"kind"`
	Name       string   `json:"name"`
	FromDigest string   `json:"fromDigest"`
	ToDigest   string   `json:"toDigest"`
}

// Selector is the new-host selector pointer: a link in the switch root that
// names the release new hosts launch from. Existing hosts are never touched.
type Selector struct {
	FromRelease string `json:"fromRelease"`
	ToRelease   string `json:"toRelease"`
	ToDigest    string `json:"toDigest"` // sha256 of releases/<to>/ao
}

// BackupRef binds the plan to a viable backup receipt.
type BackupRef struct {
	Root         string `json:"root"`
	ID           string `json:"id"`
	ManifestHash string `json:"manifestSha256"`
}

// BarrierRef binds the plan to a committed drain barrier.
type BarrierRef struct {
	PlanID string `json:"planId"`
	Epoch  int64  `json:"epoch"`
}

// Plan is the immutable transition. Every path is derived from Root and
// validated names; the plan carries no command.
type Plan struct {
	ID         string     `json:"id"`
	Scope      string     `json:"scope"`
	Executor   string     `json:"executor"`
	Root       string     `json:"root"`
	Selector   Selector   `json:"selector"`
	Units      []Unit     `json:"units"`
	Backup     BackupRef  `json:"backup"`
	Barrier    BarrierRef `json:"barrier"`
	EvidenceAt time.Time  `json:"evidenceAt"`
	Expires    time.Time  `json:"expires"`
}

// Digest is the canonical identity an approval signs.
func (p Plan) Digest() string {
	b, _ := json.Marshal(p)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Validate checks the plan's shape and every path it implies.
func (p Plan) Validate() error {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalidPlan, fmt.Sprintf(f, a...)) }
	switch {
	case !idPattern.MatchString(p.ID), !idPattern.MatchString(p.Executor):
		return bad("id or executor")
	case strings.TrimSpace(p.Scope) == "":
		return bad("scope")
	case !filepath.IsAbs(p.Root) || filepath.Clean(p.Root) != p.Root:
		return bad("root must be absolute and clean")
	case !releasePattern.MatchString(p.Selector.FromRelease), !releasePattern.MatchString(p.Selector.ToRelease),
		p.Selector.FromRelease == p.Selector.ToRelease:
		return bad("selector releases")
	case !digestPattern.MatchString(p.Selector.ToDigest):
		return bad("selector digest")
	case !idPattern.MatchString(p.Backup.ID), p.Backup.ManifestHash == "", !filepath.IsAbs(p.Backup.Root),
		filepath.Clean(p.Backup.Root) != p.Backup.Root:
		return bad("backup reference")
	case p.Barrier.PlanID == "", p.Barrier.Epoch <= 0:
		return bad("barrier reference")
	case p.EvidenceAt.IsZero(), !p.Expires.After(p.EvidenceAt):
		return bad("evidence time or expiry")
	case len(p.Units) == 0:
		return bad("no units")
	}
	seen := map[string]bool{}
	for _, u := range p.Units {
		m := unitPattern.FindStringSubmatch(u.Name)
		if len(m) != 2 || UnitKind(m[1]) != u.Kind {
			return fmt.Errorf("%w: unit %q is not a typed controller, poller or gateway unit", ErrUnsafeStopScope, u.Name)
		}
		if seen[u.Name] || !digestPattern.MatchString(u.FromDigest) || !digestPattern.MatchString(u.ToDigest) {
			return bad("unit %q", u.Name)
		}
		seen[u.Name] = true
	}
	return nil
}

// Approval is the owner's signed approval of one plan digest.
type Approval struct {
	PlanDigest string `json:"planDigest"`
	Approver   string `json:"approver"`
	Signature  []byte `json:"signature"`
}

func approvalMessage(planDigest string) []byte {
	return []byte("switch-approval-v1\x00" + planDigest)
}

// Approve signs a plan. It is the owner's tool; the executor never holds a
// private key.
func Approve(key ed25519.PrivateKey, approver string, p Plan) Approval {
	d := p.Digest()
	return Approval{PlanDigest: d, Approver: approver, Signature: ed25519.Sign(key, approvalMessage(d))}
}

func (a Approval) verify(pub ed25519.PublicKey, p Plan, executor string) error {
	if a.Approver == "" || a.Approver == executor || len(pub) != ed25519.PublicKeySize ||
		a.PlanDigest != p.Digest() || !ed25519.Verify(pub, approvalMessage(a.PlanDigest), a.Signature) {
		return ErrNotApproved
	}
	return nil
}
