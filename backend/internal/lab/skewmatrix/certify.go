package skewmatrix

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// Record is one observed outcome for a cell, with a pointer to its evidence.
type Record struct {
	CellID   string
	Result   Result
	Evidence string
}

// Report is the comparison of recorded outcomes against the matrix.
type Report struct {
	Missing    []string // cells with no recorded outcome
	Mismatched []string // recorded outcome differs from the expected one
	Unexpected []string // records for cells the matrix does not require
	Duplicate  []string // cells recorded more than once
}

// Clean reports whether every cell has exactly one matching outcome.
func (r Report) Clean() bool {
	return len(r.Missing)+len(r.Mismatched)+len(r.Unexpected)+len(r.Duplicate) == 0
}

// Evaluate compares records against the matrix. A record without evidence does
// not count as recorded.
func Evaluate(m Matrix, recs []Record) Report {
	want := map[string]Result{}
	for _, c := range m.Cells {
		want[c.ID()] = c.Expected
	}
	got := map[string]Result{}
	var rep Report
	for _, r := range recs {
		exp, known := want[r.CellID]
		switch {
		case !known:
			rep.Unexpected = append(rep.Unexpected, r.CellID)
			continue
		case r.Evidence == "":
			continue
		}
		if _, dup := got[r.CellID]; dup {
			rep.Duplicate = append(rep.Duplicate, r.CellID)
			continue
		}
		got[r.CellID] = r.Result
		if r.Result != exp {
			rep.Mismatched = append(rep.Mismatched, r.CellID)
		}
	}
	for id := range want {
		if _, ok := got[id]; !ok {
			rep.Missing = append(rep.Missing, id)
		}
	}
	for _, s := range [][]string{rep.Missing, rep.Mismatched, rep.Unexpected, rep.Duplicate} {
		sort.Strings(s)
	}
	return rep
}

// Certified is the stored last certified matrix.
type Certified struct {
	Matrix  Matrix
	Records []Record
}

// Store keeps the last certified matrix in one file under a directory the
// caller owns (a disposable copy, never production state).
type Store struct{ Dir string }

func (s Store) path() string { return filepath.Join(s.Dir, "certified-matrix.json") }

// Load returns the last certified matrix, or (nil, nil) when none exists. A
// file whose digest no longer matches its content is corrupt, never trusted.
func (s Store) Load() (*Certified, error) {
	b, err := os.ReadFile(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	var c Certified
	if err := json.Unmarshal(b, &c); err != nil || c.Matrix.Digest == "" || !wellFormed(c.Matrix) {
		return nil, fmt.Errorf("%w: digest does not match", ErrCorrupt)
	}
	if !Evaluate(c.Matrix, c.Records).Clean() {
		return nil, fmt.Errorf("%w: records no longer satisfy the matrix", ErrCorrupt)
	}
	return &c, nil
}

// Certify records the candidate as the last certified matrix. pinned is the
// matrix digest from a trusted source independent of the candidate. On any
// failure the previous certified matrix is left untouched.
func (s Store) Certify(candidate Matrix, recs []Record, pinned string) error {
	if pinned == "" || candidate.Digest != pinned || !wellFormed(candidate) {
		return ErrMismatchedCandidate
	}
	if rep := Evaluate(candidate, recs); !rep.Clean() {
		return fmt.Errorf("%w: %d missing, %d mismatched, %d unexpected, %d duplicate", ErrNotCertified,
			len(rep.Missing), len(rep.Mismatched), len(rep.Unexpected), len(rep.Duplicate))
	}
	b, err := json.Marshal(Certified{Matrix: candidate, Records: recs})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, "certified-*.tmp")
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
	return os.Rename(tmp.Name(), s.path())
}
