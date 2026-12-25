package backupplan

import (
	"fmt"
	"slices"
	"strconv"
)

func fileFields(r FileRef) map[string]string {
	return map[string]string{"path": r.Path, "sha256": r.SHA256, "size": strconv.FormatInt(r.Size, 10)}
}

func fileFromFields(f map[string]string) (FileRef, error) {
	n, err := strconv.ParseInt(f["size"], 10, 64)
	if err != nil || f["path"] == "" || f["sha256"] == "" {
		return FileRef{}, fmt.Errorf("%w: file record", ErrJournalCorrupt)
	}
	return FileRef{Path: f["path"], SHA256: f["sha256"], Size: n}, nil
}

// anchored is the expectation reconstructed from the verified journal alone.
// The manifest file and the backup tree are mutable; this is what they are
// compared against.
type anchored struct {
	Manifest     Manifest
	ManifestHash string // from the committed record
}

// fromJournal rebuilds the manifest from snapshot, sidecar, retained and
// committed records. Every one must be present exactly as the backup phase
// writes it: planned, snapshot, sidecars, retained, committed.
func fromJournal(id string, recs []Record) (anchored, error) {
	a := anchored{Manifest: Manifest{Format: manifestFormat, ID: id, Sidecars: []FileRef{}, Retained: []FileRef{}}}
	var snap, committed bool
	for _, r := range recs {
		switch r.Event {
		case EventSnapshot:
			if snap {
				return a, fmt.Errorf("%w: duplicate snapshot", ErrJournalCorrupt)
			}
			snap = true
			seq, e1 := strconv.ParseInt(r.Fields["changeSeq"], 10, 64)
			ver, e2 := strconv.ParseInt(r.Fields["schemaVersion"], 10, 64)
			ref, e3 := fileFromFields(r.Fields)
			if e1 != nil || e2 != nil || e3 != nil || ref.Path != dbName {
				return a, fmt.Errorf("%w: snapshot record", ErrJournalCorrupt)
			}
			a.Manifest.DB, a.Manifest.Mark = ref, Watermark{ChangeSeq: seq, SchemaVersion: ver}
		case EventSidecar, EventRetained:
			ref, err := fileFromFields(r.Fields)
			if err != nil {
				return a, err
			}
			if r.Event == EventSidecar {
				a.Manifest.Sidecars = append(a.Manifest.Sidecars, ref)
			} else {
				a.Manifest.Retained = append(a.Manifest.Retained, ref)
			}
		case EventCommitted:
			committed = true
			a.ManifestHash = r.Fields["manifestSha256"]
		}
	}
	if !snap || !committed || a.ManifestHash == "" {
		return a, fmt.Errorf("%w: backup is not fully recorded", ErrNoReceipt)
	}
	return a, nil
}

func refPaths(refs []FileRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.Path
	}
	return out
}

// bindPlan requires the journal-recorded sidecar and retained sets to be the
// plan's, so neither can be dropped or widened by editing the backup.
func (a anchored) bindPlan(p Plan) error {
	if !slices.Equal(refPaths(a.Manifest.Sidecars), append([]string{}, p.Sidecars...)) {
		return fmt.Errorf("%w: sidecar set differs from plan", ErrMismatch)
	}
	if !slices.Equal(refPaths(a.Manifest.Retained), append([]string{}, p.Retain...)) {
		return fmt.Errorf("%w: retained set differs from plan", ErrMismatch)
	}
	return nil
}

// sameManifest reports whether the on-disk manifest equals the journal's.
func sameManifest(a, b Manifest) bool {
	return a.Format == b.Format && a.ID == b.ID && a.DB == b.DB && a.Mark == b.Mark &&
		slices.Equal(a.Sidecars, b.Sidecars) && slices.Equal(a.Retained, b.Retained)
}
