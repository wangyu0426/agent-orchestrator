package releasedossier

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Decision is the owner's choice.
type Decision string

// The four owner decisions.
const (
	Accept Decision = "accept"
	Narrow Decision = "narrow"
	Defer  Decision = "defer"
	Reject Decision = "reject"
)

// Record is the human owner's decision. It is its own input: nothing derives
// it from a merge, a CI result or an automation identity.
type Record struct {
	DossierID   string // dossier decided on
	Dossier     string // its digest, so a rebuilt dossier needs a new decision
	Decision    Decision
	Owner       string
	Attestation string   // reference to the owner's explicit act
	Artifacts   []string // exact artifact digests approved (accept/narrow)
	Scope       []string // exact tuples approved (accept/narrow)
	Reason      string
	At          time.Time
}

// Approved is the currently approved release set. It authorizes no deploy,
// merge, production plan or root closure; those need separate approval.
type Approved struct {
	Dossier   string
	Decision  Decision
	Artifacts []string
	Scope     []string
	Owner     string
	Digest    string
}

type approvedFile struct {
	Current  *Approved
	Previous []Approved // retained history, newest last
	Digest   string
}

func fileDigest(f approvedFile) string {
	f.Digest = ""
	b, _ := json.Marshal(f)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func approvedDigest(a Approved) string {
	a.Digest = ""
	b, _ := json.Marshal(a)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Store keeps dossiers and decisions under a directory the caller owns (never
// production state). Dossiers and decisions are written once.
type Store struct{ Dir string }

func (s Store) name(kind, key string) (string, error) {
	if key == "" || filepath.Base(key) != key || key == "." || key == ".." {
		return "", fmt.Errorf("%w: name %q", ErrInvalid, key)
	}
	return filepath.Join(s.Dir, key+"."+kind+".json"), nil
}

func (s Store) writeOnce(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrExists
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

// SaveDossier stores a dossier once; it is immutable afterwards.
func (s Store) SaveDossier(d Dossier) error {
	if !d.Verify() {
		return ErrCorrupt
	}
	p, err := s.name("dossier", d.ID)
	if err != nil {
		return err
	}
	return s.writeOnce(p, d)
}

// LoadDossier returns a stored dossier or ErrCorrupt.
func (s Store) LoadDossier(id string) (Dossier, error) {
	p, err := s.name("dossier", id)
	if err != nil {
		return Dossier{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return Dossier{}, err
	}
	var d Dossier
	if json.Unmarshal(b, &d) != nil || !d.Verify() {
		return Dossier{}, ErrCorrupt
	}
	return d, nil
}

// Current returns the approved set, or (nil, nil) when none was ever approved.
func (s Store) Current() (*Approved, error) {
	f, err := s.loadApproved()
	if err != nil {
		return nil, err
	}
	return f.Current, nil
}

// Previous returns the retained earlier approved sets, oldest first.
func (s Store) Previous() ([]Approved, error) {
	f, err := s.loadApproved()
	return f.Previous, err
}

func (s Store) approvedPath() string { return filepath.Join(s.Dir, "approved-set.json") }

func (s Store) loadApproved() (approvedFile, error) {
	b, err := os.ReadFile(s.approvedPath())
	if errors.Is(err, os.ErrNotExist) {
		return approvedFile{}, nil
	}
	if err != nil {
		return approvedFile{}, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	var f approvedFile
	if json.Unmarshal(b, &f) != nil || f.Digest != fileDigest(f) {
		return approvedFile{}, ErrCorrupt
	}
	if f.Current != nil && f.Current.Digest != approvedDigest(*f.Current) {
		return approvedFile{}, ErrCorrupt
	}
	return f, nil
}

// Decide records the owner's decision for a stored dossier. The dossier is
// re-reconciled against the trusted inputs at decision time, so a changed
// revision or artifact requires requalification. Defer and Reject never touch
// the approved set. Accept and Narrow replace it, retaining the previous one;
// on any error the previous approved set is left as it was. A decision is
// recorded once per dossier.
func (s Store) Decide(r Record, t Trusted) error {
	d, err := s.LoadDossier(r.DossierID)
	if err != nil {
		return err
	}
	if r.Dossier != d.Digest {
		return fmt.Errorf("%w: record names a different dossier digest", ErrRequalify)
	}
	if r.Owner == "" || r.Attestation == "" || !slices.Contains(t.Owners, r.Owner) {
		return ErrNotOwner
	}
	switch r.Decision {
	case Defer, Reject:
		if r.Reason == "" {
			return fmt.Errorf("%w: %s requires a reason", ErrInvalid, r.Decision)
		}
		return s.writeDecision(r)
	case Accept, Narrow:
	default:
		return fmt.Errorf("%w: unknown decision %q", ErrInvalid, r.Decision)
	}
	if blockers := Reconcile(d, t); len(blockers) > 0 {
		// A blocker found now that the stored dossier did not carry means an
		// input changed; one it already carried means it was never acceptable.
		if d.Ready() {
			return fmt.Errorf("%w: %s", ErrRequalify, blockers[0])
		}
		return fmt.Errorf("%w: %s", ErrNotAcceptable, blockers[0])
	}
	if !d.Ready() {
		return ErrNotAcceptable
	}
	wantArt := sorted(artifactDigests(d))
	if !slices.Equal(sorted(r.Artifacts), wantArt) {
		return fmt.Errorf("%w: artifact set", ErrScope)
	}
	scope := sorted(r.Scope)
	if len(scope) == 0 || hasDup(scope) {
		return fmt.Errorf("%w: empty or duplicate scope", ErrScope)
	}
	switch r.Decision {
	case Accept:
		if !slices.Equal(scope, d.Scope) {
			return fmt.Errorf("%w: accept must name the exact approved scope", ErrScope)
		}
	case Narrow:
		for _, x := range scope {
			if !slices.Contains(d.Scope, x) {
				return fmt.Errorf("%w: %q is outside the dossier scope", ErrScope, x)
			}
		}
		if len(scope) >= len(d.Scope) {
			return fmt.Errorf("%w: narrow must drop at least one tuple", ErrScope)
		}
	}
	f, err := s.loadApproved()
	if err != nil {
		return err
	}
	resume := false
	if err := s.writeDecision(r); errors.Is(err, ErrExists) {
		// A previous attempt may have recorded this exact decision and then
		// failed to apply it. Resume only the identical record.
		same, serr := s.sameDecision(r)
		if serr != nil || !same {
			return ErrExists
		}
		resume = true
	} else if err != nil {
		return err
	}
	if resume && f.Current != nil && f.Current.Dossier == d.Digest {
		return nil // already applied
	}
	if resume && slices.ContainsFunc(f.Previous, func(a Approved) bool { return a.Dossier == d.Digest }) {
		return ErrExists // applied earlier and since superseded
	}
	if f.Current != nil {
		f.Previous = append(f.Previous, *f.Current)
	}
	a := Approved{Dossier: d.Digest, Decision: r.Decision, Artifacts: wantArt, Scope: scope, Owner: r.Owner}
	a.Digest = approvedDigest(a)
	f.Current = &a
	f.Digest = fileDigest(f)
	return s.replaceApproved(f)
}

func (s Store) writeDecision(r Record) error {
	p, err := s.name("decision", r.DossierID)
	if err != nil {
		return err
	}
	return s.writeOnce(p, r)
}

func (s Store) replaceApproved(f approvedFile) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, "approved-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.approvedPath())
}

func artifactDigests(d Dossier) []string {
	out := make([]string, 0, len(d.Artifacts))
	for _, a := range d.Artifacts {
		out = append(out, a.Digest)
	}
	return out
}

func hasDup(s []string) bool {
	for i := 1; i < len(s); i++ {
		if s[i] == s[i-1] {
			return true
		}
	}
	return false
}

func (s Store) sameDecision(r Record) (bool, error) {
	p, err := s.name("decision", r.DossierID)
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return false, err
	}
	var got Record
	if err := json.Unmarshal(b, &got); err != nil {
		return false, err
	}
	want, _ := json.Marshal(r)
	have, _ := json.Marshal(got)
	return bytes.Equal(want, have), nil
}
