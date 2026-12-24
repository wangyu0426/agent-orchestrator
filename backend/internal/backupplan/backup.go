package backupplan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

const (
	dbName         = "ao.db"
	stagingPrefix  = ".staging-"
	manifestName   = "manifest.json"
	sidecarDir     = "sidecars"
	manifestFormat = 1
)

var (
	// ErrInvalidPlan rejects a plan that is unsafe or incomplete.
	ErrInvalidPlan = errors.New("backupplan: invalid plan")
	// ErrMismatch means a restore comparison failed; no viable receipt exists.
	ErrMismatch = errors.New("backupplan: restore does not match backup")
	// ErrNoReceipt means a backup has no viable receipt.
	ErrNoReceipt = errors.New("backupplan: no viable receipt")
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Plan describes one scratch backup and validation. Every path is explicit.
type Plan struct {
	ID         string   // backup name, a single path segment
	SourceDir  string   // data dir holding ao.db; opened read-only
	BackupRoot string   // scratch root; must be outside SourceDir
	RestoreDir string   // isolated scratch dir for the restore; must be new
	Sidecars   []string // private sidecars, relative to SourceDir; all required
	Retain     []string // retained artifacts (for example predecessor backups), absolute
}

// Watermark is the logical position captured in a snapshot.
type Watermark struct {
	ChangeSeq     int64 `json:"changeSeq"`
	SchemaVersion int64 `json:"schemaVersion"`
}

// FileRef names a file by relative path and content digest.
type FileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest is written into the backup before it is committed.
type Manifest struct {
	Format   int       `json:"format"`
	ID       string    `json:"id"`
	DB       FileRef   `json:"db"`
	Mark     Watermark `json:"watermark"`
	Sidecars []FileRef `json:"sidecars"`
	Retained []FileRef `json:"retained"`
}

// Receipt records a passed validation. It exists only when all comparisons
// matched.
type Receipt struct {
	ID            string    `json:"id"`
	ManifestHash  string    `json:"manifestSha256"`
	Mark          Watermark `json:"watermark"`
	SourceAtCheck Watermark `json:"sourceAtCheck"`
	// LaterWrites is the change-log distance the source advanced past the
	// snapshot. The restore reflects the watermark, so this is informational.
	LaterWrites int64 `json:"laterWrites"`
}

// canonical resolves the deepest existing prefix of path through symlinks and
// appends the not-yet-existing remainder, so aliases (".." segments, symlinked
// parents) compare equal to the directory they name.
func canonical(path string) (string, error) {
	path = filepath.Clean(path)
	rest := ""
	for cur := path; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// validate checks the plan and returns it with directories and retained
// paths canonicalised; all later I/O uses the returned plan.
func (p Plan) validate() (Plan, error) {
	if !idPattern.MatchString(p.ID) || strings.HasPrefix(p.ID, ".") {
		return p, fmt.Errorf("%w: id", ErrInvalidPlan)
	}
	for _, d := range []string{p.SourceDir, p.BackupRoot, p.RestoreDir} {
		if !filepath.IsAbs(d) {
			return p, fmt.Errorf("%w: paths must be absolute", ErrInvalidPlan)
		}
	}
	dirs := []*string{&p.SourceDir, &p.BackupRoot, &p.RestoreDir}
	for _, d := range dirs {
		c, err := canonical(*d)
		if err != nil {
			return p, fmt.Errorf("%w: %w", ErrInvalidPlan, err)
		}
		*d = c
	}
	for i, a := range dirs {
		for _, b := range dirs[i+1:] {
			if *a == *b || within(*a, *b) || within(*b, *a) {
				return p, fmt.Errorf("%w: %s and %s overlap", ErrInvalidPlan, *a, *b)
			}
		}
	}
	for _, s := range p.Sidecars {
		if s == "" || filepath.IsAbs(s) || !filepath.IsLocal(s) || s == dbName {
			return p, fmt.Errorf("%w: sidecar %q", ErrInvalidPlan, s)
		}
	}
	retain := make([]string, len(p.Retain))
	for i, r := range p.Retain {
		if !filepath.IsAbs(r) {
			return p, fmt.Errorf("%w: retained %q", ErrInvalidPlan, r)
		}
		retain[i] = filepath.Clean(r)
	}
	p.Retain = retain
	return p, nil
}

func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

func dbURI(dir string) string {
	u := url.URL{Path: filepath.Join(dir, dbName)}
	return "file:" + u.EscapedPath() + "?mode=ro&_pragma=busy_timeout(5000)"
}

func readMark(ctx context.Context, dir string) (Watermark, error) {
	db, err := sql.Open("sqlite", dbURI(dir))
	if err != nil {
		return Watermark{}, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	var w Watermark
	// COALESCE: an empty change_log or version table is watermark zero.
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM change_log`).Scan(&w.ChangeSeq); err != nil {
		return w, fmt.Errorf("read change_log watermark: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id),0) FROM goose_db_version`).Scan(&w.SchemaVersion); err != nil {
		return w, fmt.Errorf("read schema watermark: %w", err)
	}
	return w, nil
}

func integrity(ctx context.Context, dir string) error {
	db, err := sql.Open("sqlite", dbURI(dir))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var msgs []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return err
		}
		if m != "ok" {
			msgs = append(msgs, m)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(msgs) > 0 {
		return fmt.Errorf("%w: integrity_check: %s", ErrMismatch, strings.Join(msgs, "; "))
	}
	return nil
}

func hashFile(path string) (FileRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return FileRef{}, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return FileRef{}, err
	}
	return FileRef{SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

// copyFile copies src to dst (mode 0600) through ops, syncing before close.
func copyFile(ops Ops, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := ops.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func writeFile(ops Ops, path string, data []byte) error {
	f, err := ops.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// Backup snapshots the source into BackupRoot/<ID> and returns its manifest.
// The snapshot is built in a staging directory and renamed into place only
// when complete. On any failure the staging directory is left for
// DiscardStaging and nothing is committed.
func Backup(ctx context.Context, ops Ops, p Plan) (Manifest, error) {
	p, err := p.validate()
	if err != nil {
		return Manifest{}, err
	}
	if _, err := os.Stat(filepath.Join(p.SourceDir, dbName)); err != nil {
		return Manifest{}, fmt.Errorf("%w: source database: %w", ErrInvalidPlan, err)
	}
	if err := os.MkdirAll(p.BackupRoot, 0o700); err != nil {
		return Manifest{}, err
	}
	final := filepath.Join(p.BackupRoot, p.ID)
	if _, err := os.Lstat(final); err == nil {
		return Manifest{}, fmt.Errorf("%w: backup %s already exists", ErrInvalidPlan, p.ID)
	}
	j, err := OpenJournal(ops, final+".journal")
	if err != nil {
		return Manifest{}, err
	}
	m, err := backup(ctx, ops, p, j, final)
	if err != nil {
		// Best effort: the journal itself may be the failing component.
		_ = j.Append(EventFailed, map[string]string{"phase": "backup", "error": err.Error()})
		return Manifest{}, err
	}
	return m, nil
}

func backup(ctx context.Context, ops Ops, p Plan, j *Journal, final string) (Manifest, error) {
	if err := j.Append(EventPlanned, map[string]string{"id": p.ID, "journalVersion": strconv.Itoa(JournalVersion)}); err != nil {
		return Manifest{}, err
	}
	stage := filepath.Join(p.BackupRoot, stagingPrefix+p.ID)
	if err := os.Mkdir(stage, 0o700); err != nil {
		return Manifest{}, err
	}
	snap := filepath.Join(stage, dbName)
	src, err := sql.Open("sqlite", dbURI(p.SourceDir))
	if err != nil {
		return Manifest{}, err
	}
	src.SetMaxOpenConns(1)
	// VACUUM INTO takes a bound parameter, so no path is spliced into SQL.
	_, err = src.ExecContext(ctx, "VACUUM INTO ?", snap)
	_ = src.Close()
	if err != nil {
		return Manifest{}, fmt.Errorf("snapshot: %w", err)
	}
	if err := fsyncPath(snap); err != nil {
		return Manifest{}, err
	}
	if err := integrity(ctx, stage); err != nil {
		return Manifest{}, err
	}
	mark, err := readMark(ctx, stage)
	if err != nil {
		return Manifest{}, err
	}
	dbRef, err := hashFile(snap)
	if err != nil {
		return Manifest{}, err
	}
	dbRef.Path = dbName
	snapFields := fileFields(dbRef)
	snapFields["changeSeq"] = strconv.FormatInt(mark.ChangeSeq, 10)
	snapFields["schemaVersion"] = strconv.FormatInt(mark.SchemaVersion, 10)
	if err := j.Append(EventSnapshot, snapFields); err != nil {
		return Manifest{}, err
	}
	m := Manifest{Format: manifestFormat, ID: p.ID, DB: dbRef, Mark: mark, Sidecars: []FileRef{}, Retained: []FileRef{}}
	for _, rel := range p.Sidecars {
		dst := filepath.Join(stage, sidecarDir, rel)
		if err := copyFile(ops, filepath.Join(p.SourceDir, rel), dst); err != nil {
			return Manifest{}, fmt.Errorf("sidecar %s: %w", rel, err)
		}
		ref, err := hashFile(dst)
		if err != nil {
			return Manifest{}, err
		}
		ref.Path = rel
		m.Sidecars = append(m.Sidecars, ref)
		if err := j.Append(EventSidecar, fileFields(ref)); err != nil {
			return Manifest{}, err
		}
	}
	for _, r := range p.Retain {
		ref, err := hashFile(r)
		if err != nil {
			return Manifest{}, fmt.Errorf("retained artifact %s: %w", r, err)
		}
		ref.Path = r
		m.Retained = append(m.Retained, ref)
		if err := j.Append(EventRetained, fileFields(ref)); err != nil {
			return Manifest{}, err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return Manifest{}, err
	}
	if err := writeFile(ops, filepath.Join(stage, manifestName), b); err != nil {
		return Manifest{}, err
	}
	if err := ops.Rename(stage, final); err != nil {
		return Manifest{}, fmt.Errorf("commit: %w", err)
	}
	if err := j.Append(EventCommitted, map[string]string{"dir": p.ID, "manifestSha256": manifestHash(b)}); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func fsyncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func manifestHash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Validate restores a committed backup into the isolated RestoreDir and
// compares it with the manifest: integrity, content digests, watermark and
// private sidecars. It also measures later writes on the source. A receipt is
// written only when every comparison matches; on any mismatch the journal
// records failure and no receipt exists.
func Validate(ctx context.Context, ops Ops, p Plan) (Receipt, error) {
	p, err := p.validate()
	if err != nil {
		return Receipt{}, err
	}
	final := filepath.Join(p.BackupRoot, p.ID)
	jpath := final + ".journal"
	raw, err := os.ReadFile(jpath)
	if err != nil {
		return Receipt{}, err
	}
	recs, err := ReadJournal(raw)
	if err != nil && (!errors.Is(err, ErrJournalIncomplete) || errors.Is(err, ErrJournalTorn)) {
		// Corrupt, unsupported or torn: appending would bury the damage.
		return Receipt{}, err
	}
	if len(recs) == 0 || recs[len(recs)-1].Event != EventCommitted {
		return Receipt{}, fmt.Errorf("%w: backup %s is not committed", ErrNoReceipt, p.ID)
	}
	want, err := fromJournal(p.ID, recs)
	if err != nil {
		return Receipt{}, err
	}
	if err := want.bindPlan(p); err != nil {
		return Receipt{}, err
	}
	j := &Journal{ops: ops, path: jpath, seq: len(recs), prev: recs[len(recs)-1].Hash}
	r, err := validate(ctx, ops, p, final, j, want)
	if err != nil {
		_ = j.Append(EventFailed, map[string]string{"phase": "validate", "error": err.Error()})
		return Receipt{}, err
	}
	return r, nil
}

func validate(ctx context.Context, ops Ops, p Plan, final string, j *Journal, want anchored) (Receipt, error) {
	mb, err := os.ReadFile(filepath.Join(final, manifestName))
	if err != nil {
		return Receipt{}, fmt.Errorf("%w: manifest: %w", ErrMismatch, err)
	}
	var disk Manifest
	if err := json.Unmarshal(mb, &disk); err != nil || manifestHash(mb) != want.ManifestHash || !sameManifest(disk, want.Manifest) {
		return Receipt{}, fmt.Errorf("%w: manifest differs from committed journal", ErrMismatch)
	}
	// From here on only journal-anchored values are used.
	m := want.Manifest
	if err := os.Mkdir(p.RestoreDir, 0o700); err != nil {
		return Receipt{}, fmt.Errorf("%w: restore dir must be new: %w", ErrInvalidPlan, err)
	}
	if err := copyFile(ops, filepath.Join(final, dbName), filepath.Join(p.RestoreDir, dbName)); err != nil {
		return Receipt{}, err
	}
	got, err := hashFile(filepath.Join(p.RestoreDir, dbName))
	if err != nil {
		return Receipt{}, err
	}
	if got.SHA256 != m.DB.SHA256 || got.Size != m.DB.Size {
		return Receipt{}, fmt.Errorf("%w: database digest", ErrMismatch)
	}
	if err := integrity(ctx, p.RestoreDir); err != nil {
		return Receipt{}, err
	}
	mark, err := readMark(ctx, p.RestoreDir)
	if err != nil {
		return Receipt{}, err
	}
	if mark != m.Mark {
		return Receipt{}, fmt.Errorf("%w: watermark %+v != %+v", ErrMismatch, mark, m.Mark)
	}
	for _, s := range m.Sidecars {
		// The sidecar must exist in the backup and be restorable intact.
		src := filepath.Join(final, sidecarDir, s.Path)
		dst := filepath.Join(p.RestoreDir, s.Path)
		if err := copyFile(ops, src, dst); err != nil {
			return Receipt{}, fmt.Errorf("%w: missing private sidecar %s: %w", ErrMismatch, s.Path, err)
		}
		g, err := hashFile(dst)
		if err != nil {
			return Receipt{}, err
		}
		if g.SHA256 != s.SHA256 || g.Size != s.Size {
			return Receipt{}, fmt.Errorf("%w: sidecar %s digest", ErrMismatch, s.Path)
		}
	}
	for _, r := range m.Retained {
		g, err := hashFile(r.Path)
		if err != nil || g.SHA256 != r.SHA256 {
			return Receipt{}, fmt.Errorf("%w: retained artifact %s", ErrMismatch, r.Path)
		}
	}
	live, err := readMark(ctx, p.SourceDir)
	if err != nil {
		return Receipt{}, err
	}
	later := live.ChangeSeq - m.Mark.ChangeSeq
	if later < 0 {
		// The source is behind its own snapshot: it was replaced or rolled back.
		return Receipt{}, fmt.Errorf("%w: source behind snapshot watermark", ErrMismatch)
	}
	if err := j.Append(EventRestored, map[string]string{"dir": p.RestoreDir}); err != nil {
		return Receipt{}, err
	}
	rc := Receipt{ID: p.ID, ManifestHash: want.ManifestHash, Mark: m.Mark, SourceAtCheck: live, LaterWrites: later}
	rb, err := json.Marshal(rc)
	if err != nil {
		return Receipt{}, err
	}
	// Journal first, then the receipt file: a crash between them leaves a
	// journal that claims a receipt the file does not back, which LoadReceipt
	// rejects.
	if err := writeFile(ops, final+".receipt.json", rb); err != nil {
		return Receipt{}, err
	}
	if err := j.Append(EventReceipt, map[string]string{"manifestSha256": rc.ManifestHash, "receiptSha256": manifestHash(rb)}); err != nil {
		_ = os.Remove(final + ".receipt.json")
		return Receipt{}, err
	}
	return rc, nil
}

// LoadReceipt returns the viable receipt for a backup. It requires a verified
// journal ending in a receipt record, a receipt file, and a manifest that
// still matches the receipt.
func LoadReceipt(root, id string) (Receipt, error) {
	if !idPattern.MatchString(id) {
		return Receipt{}, fmt.Errorf("%w: id", ErrInvalidPlan)
	}
	final := filepath.Join(root, id)
	raw, err := os.ReadFile(final + ".journal")
	if err != nil {
		return Receipt{}, fmt.Errorf("%w: %w", ErrNoReceipt, err)
	}
	recs, err := ReadJournal(raw)
	if err != nil || recs[len(recs)-1].Event != EventReceipt {
		return Receipt{}, fmt.Errorf("%w: journal does not end in a receipt", ErrNoReceipt)
	}
	want, err := fromJournal(id, recs)
	if err != nil {
		return Receipt{}, err
	}
	rb, err := os.ReadFile(final + ".receipt.json")
	if err != nil {
		return Receipt{}, fmt.Errorf("%w: %w", ErrNoReceipt, err)
	}
	last := recs[len(recs)-1].Fields
	if manifestHash(rb) != last["receiptSha256"] || last["manifestSha256"] != want.ManifestHash {
		return Receipt{}, fmt.Errorf("%w: receipt does not match journal", ErrNoReceipt)
	}
	var rc Receipt
	if err := json.Unmarshal(rb, &rc); err != nil {
		return Receipt{}, fmt.Errorf("%w: %w", ErrNoReceipt, err)
	}
	mb, err := os.ReadFile(filepath.Join(final, manifestName))
	if err != nil || manifestHash(mb) != want.ManifestHash {
		return Receipt{}, fmt.Errorf("%w: manifest does not match", ErrNoReceipt)
	}
	var disk Manifest
	if err := json.Unmarshal(mb, &disk); err != nil || !sameManifest(disk, want.Manifest) {
		return Receipt{}, fmt.Errorf("%w: manifest does not match journal", ErrNoReceipt)
	}
	if rc.ID != id || rc.ManifestHash != want.ManifestHash || rc.Mark != want.Manifest.Mark ||
		rc.LaterWrites < 0 || rc.LaterWrites != rc.SourceAtCheck.ChangeSeq-rc.Mark.ChangeSeq {
		return Receipt{}, fmt.Errorf("%w: receipt fields are inconsistent", ErrNoReceipt)
	}
	return rc, nil
}

// DiscardStaging removes incomplete staging directories under root and
// nothing else: committed backups, journals and receipts are never touched.
func DiscardStaging(ops Ops, root string) ([]string, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), stagingPrefix) {
			continue
		}
		if err := ops.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			return removed, err
		}
		removed = append(removed, e.Name())
	}
	return removed, nil
}
