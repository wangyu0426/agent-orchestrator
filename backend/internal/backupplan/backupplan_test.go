package backupplan

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

type fixture struct {
	src, root, restore string
	plan               Plan
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	f := &fixture{src: filepath.Join(base, "src"), root: filepath.Join(base, "bk"), restore: filepath.Join(base, "restore")}
	if err := os.MkdirAll(f.src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.src, "provider.key"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openSrc(t, f.src)
	for _, q := range []string{
		`CREATE TABLE goose_db_version (version_id INTEGER NOT NULL)`,
		`INSERT INTO goose_db_version VALUES (1),(7)`,
		`CREATE TABLE change_log (seq INTEGER PRIMARY KEY AUTOINCREMENT, payload TEXT)`,
		`CREATE TABLE facts (id INTEGER PRIMARY KEY, v TEXT)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	f.plan = Plan{ID: "b1", SourceDir: f.src, BackupRoot: f.root, RestoreDir: f.restore, Sidecars: []string{"provider.key"}}
	return f
}

func openSrc(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, dbName)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func write(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO facts(v) VALUES ('x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO change_log(payload) VALUES ('x')`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackupAmidWALWritesRestoresConsistently(t *testing.T) {
	f := newFixture(t)
	db := openSrc(t, f.src)
	defer db.Close()
	write(t, db, 20)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				tx, err := db.Begin()
				if err != nil {
					return
				}
				_, _ = tx.Exec(`INSERT INTO facts(v) VALUES ('w')`)
				_, _ = tx.Exec(`INSERT INTO change_log(payload) VALUES ('w')`)
				_ = tx.Commit()
			}
		}
	}()
	m, err := Backup(context.Background(), OSOps(), f.plan)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := Validate(context.Background(), OSOps(), f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if rc.Mark != m.Mark || rc.Mark.ChangeSeq < 20 || rc.Mark.SchemaVersion != 7 {
		t.Fatalf("watermark %+v", rc.Mark)
	}
	// Each transaction writes one fact and one change_log row, so a consistent
	// snapshot has equal counts.
	r, err := sql.Open("sqlite", dbURI(f.restore))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var facts int64
	if err := r.QueryRow(`SELECT COUNT(*) FROM facts`).Scan(&facts); err != nil || facts != rc.Mark.ChangeSeq {
		t.Fatalf("facts=%d seq=%d err=%v", facts, rc.Mark.ChangeSeq, err)
	}
	if _, err := LoadReceipt(f.root, "b1"); err != nil {
		t.Fatal(err)
	}
}

func TestLaterWritesAreReportedNotMismatch(t *testing.T) {
	f := newFixture(t)
	db := openSrc(t, f.src)
	defer db.Close()
	write(t, db, 3)
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	write(t, db, 4)
	rc, err := Validate(context.Background(), OSOps(), f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if rc.LaterWrites != 4 || rc.Mark.ChangeSeq != 3 {
		t.Fatalf("%+v", rc)
	}
}

func TestMissingSidecarAtBackupFails(t *testing.T) {
	f := newFixture(t)
	f.plan.Sidecars = []string{"absent.key"}
	if _, err := Backup(context.Background(), OSOps(), f.plan); err == nil {
		t.Fatal("expected error")
	}
	assertNoCommit(t, f)
}

func TestMissingSidecarInBackupNoReceipt(t *testing.T) {
	f := newFixture(t)
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.root, "b1", sidecarDir, "provider.key")); err != nil {
		t.Fatal(err)
	}
	_, err := Validate(context.Background(), OSOps(), f.plan)
	if !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
	if _, err := LoadReceipt(f.root, "b1"); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("got %v", err)
	}
}

func TestCorruptSnapshotNoReceipt(t *testing.T) {
	f := newFixture(t)
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.root, "b1", dbName)
	b, _ := os.ReadFile(p)
	b[len(b)-1] ^= 0xff
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
	if _, err := LoadReceipt(f.root, "b1"); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("got %v", err)
	}
}

func TestSourceRolledBackIsMismatch(t *testing.T) {
	f := newFixture(t)
	db := openSrc(t, f.src)
	write(t, db, 5)
	db.Close()
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	db = openSrc(t, f.src)
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM change_log`); err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
}

type failOps struct {
	Ops
	failWriteOn string // substring of file path whose Write returns ENOSPC
	failRename  bool
}

type failFile struct {
	File
	err error
}

func (f failFile) Write(p []byte) (int, error) { return len(p) / 2, f.err }

func (o failOps) wrap() Ops {
	w := o.Ops
	w.OpenFile = func(name string, flag int, perm os.FileMode) (File, error) {
		f, err := o.OpenFile(name, flag, perm)
		if err == nil && o.failWriteOn != "" && strings.Contains(name, o.failWriteOn) {
			return failFile{File: f, err: syscall.ENOSPC}, nil
		}
		return f, err
	}
	if o.failRename {
		w.Rename = func(string, string) error { return errors.New("partial rename") }
	}
	return w
}

func assertNoCommit(t *testing.T, f *fixture) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.root, f.plan.ID)); !os.IsNotExist(err) {
		t.Fatalf("backup dir must not exist: %v", err)
	}
	if _, err := LoadReceipt(f.root, f.plan.ID); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("got %v", err)
	}
}

func TestENOSPCDuringSidecarCopyCommitsNothing(t *testing.T) {
	f := newFixture(t)
	_, err := Backup(context.Background(), failOps{Ops: OSOps(), failWriteOn: sidecarDir}.wrap(), f.plan)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("got %v", err)
	}
	assertNoCommit(t, f)
	recs, jerr := ReadJournal(mustRead(t, filepath.Join(f.root, "b1.journal")))
	if jerr != nil || recs[len(recs)-1].Event != EventFailed {
		t.Fatalf("journal %v %v", recs, jerr)
	}
}

func TestENOSPCWritingManifestCommitsNothing(t *testing.T) {
	f := newFixture(t)
	if _, err := Backup(context.Background(), failOps{Ops: OSOps(), failWriteOn: manifestName}.wrap(), f.plan); err == nil {
		t.Fatal("expected error")
	}
	assertNoCommit(t, f)
}

func TestPartialRenameLeavesOnlyStagingAndDiscardKeepsCommitted(t *testing.T) {
	f := newFixture(t)
	// A previously committed backup that must survive cleanup.
	good := f.plan
	good.ID, good.RestoreDir = "good", filepath.Join(filepath.Dir(f.restore), "restore-good")
	if _, err := Backup(context.Background(), OSOps(), good); err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(context.Background(), OSOps(), good); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(context.Background(), failOps{Ops: OSOps(), failRename: true}.wrap(), f.plan); err == nil {
		t.Fatal("expected error")
	}
	assertNoCommit(t, f)
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("validate of uncommitted: %v", err)
	}
	removed, err := DiscardStaging(OSOps(), f.root)
	if err != nil || len(removed) != 1 || removed[0] != stagingPrefix+"b1" {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if _, err := LoadReceipt(f.root, "good"); err != nil {
		t.Fatalf("committed backup damaged: %v", err)
	}
}

type journalCut struct {
	Ops
	after int
	n     int
}

func (o *journalCut) wrap() Ops {
	w := o.Ops
	w.OpenFile = func(name string, flag int, perm os.FileMode) (File, error) {
		f, err := o.OpenFile(name, flag, perm)
		if err == nil && strings.HasSuffix(name, ".journal") && flag&os.O_APPEND != 0 {
			o.n++
			if o.n > o.after {
				return failFile{File: f, err: syscall.EIO}, nil // torn half-line
			}
		}
		return f, err
	}
	return w
}

func TestJournalInterruptionIsIncompleteAndHolds(t *testing.T) {
	f := newFixture(t)
	jc := &journalCut{Ops: OSOps(), after: 3}
	if _, err := Backup(context.Background(), jc.wrap(), f.plan); err == nil {
		t.Fatal("expected error")
	}
	// The rename landed but the commit record did not: the directory exists
	// yet is not committed, so there is no receipt and validation holds.
	if _, err := LoadReceipt(f.root, "b1"); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("got %v", err)
	}
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("validate: %v", err)
	}
	_, err := ReadJournal(mustRead(t, filepath.Join(f.root, "b1.journal")))
	if !errors.Is(err, ErrJournalIncomplete) && !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("got %v", err)
	}
}

func TestJournalVersioningAndTamper(t *testing.T) {
	f := newFixture(t)
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	raw := mustRead(t, filepath.Join(f.root, "b1.journal"))
	// Committed but no terminal record yet: incomplete.
	if _, err := ReadJournal(raw); !errors.Is(err, ErrJournalIncomplete) {
		t.Fatalf("got %v", err)
	}
	if _, err := ReadJournal([]byte(strings.Replace(string(raw), `"v":1`, `"v":2`, 1))); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("got %v", err)
	}
	if _, err := ReadJournal([]byte(strings.Replace(string(raw), `"event":"snapshot"`, `"event":"receipt"`, 1))); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("got %v", err)
	}
}

func TestPlanValidation(t *testing.T) {
	f := newFixture(t)
	for name, mut := range map[string]func(*Plan){
		"bad id":           func(p *Plan) { p.ID = "../x" },
		"root in source":   func(p *Plan) { p.BackupRoot = filepath.Join(p.SourceDir, "bk") },
		"restore=source":   func(p *Plan) { p.RestoreDir = p.SourceDir },
		"abs sidecar":      func(p *Plan) { p.Sidecars = []string{"/etc/passwd"} },
		"escaping sidecar": func(p *Plan) { p.Sidecars = []string{"../k"} },
		"relative retain":  func(p *Plan) { p.Retain = []string{"x"} },
	} {
		p := f.plan
		mut(&p)
		if _, err := Backup(context.Background(), OSOps(), p); !errors.Is(err, ErrInvalidPlan) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestRetainedArtifactChangeIsMismatch(t *testing.T) {
	f := newFixture(t)
	pred := filepath.Join(t.TempDir(), "pred.bak")
	if err := os.WriteFile(pred, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.plan.Retain = []string{pred}
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pred, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func backupOf(t *testing.T, f *fixture) {
	t.Helper()
	if _, err := Backup(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
}

func TestReplacedDBAndManifestRejected(t *testing.T) {
	f := newFixture(t)
	backupOf(t, f)
	// Build a different, internally consistent database and manifest.
	other := newFixture(t)
	db := openSrc(t, other.src)
	write(t, db, 9)
	db.Close()
	other.plan.ID = "b1"
	if _, err := Backup(context.Background(), OSOps(), other.plan); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{dbName, manifestName} {
		if err := os.WriteFile(filepath.Join(f.root, "b1", n), mustRead(t, filepath.Join(other.root, "b1", n)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
	if _, err := LoadReceipt(f.root, "b1"); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("got %v", err)
	}
}

func TestManifestPathTraversalAndDroppedRetainedRejected(t *testing.T) {
	pred := filepath.Join(t.TempDir(), "pred.bak")
	if err := os.WriteFile(pred, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(string) string{
		"traversal": func(s string) string { return strings.Replace(s, `"path":"provider.key"`, `"path":"../../escaped"`, 1) },
		"dropped retained": func(s string) string {
			i := strings.Index(s, `"retained":[`)
			return s[:i] + `"retained":[]}`
		},
	} {
		f := newFixture(t)
		f.plan.Retain = []string{pred}
		backupOf(t, f)
		mp := filepath.Join(f.root, "b1", manifestName)
		if err := os.WriteFile(mp, []byte(edit(string(mustRead(t, mp)))), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrMismatch) {
			t.Fatalf("%s: got %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(f.restore), "escaped")); !os.IsNotExist(err) {
			t.Fatalf("%s: wrote outside restore dir", name)
		}
	}
}

func TestPlanSidecarSetMustMatchJournal(t *testing.T) {
	f := newFixture(t)
	backupOf(t, f)
	f.plan.Sidecars = nil
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestTornTailAfterCommitFailsClosed(t *testing.T) {
	f := newFixture(t)
	backupOf(t, f)
	jp := filepath.Join(f.root, "b1.journal")
	before := mustRead(t, jp)
	if err := os.WriteFile(jp, append(before, []byte(`{"v":1,"seq":99`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(context.Background(), OSOps(), f.plan); !errors.Is(err, ErrJournalTorn) {
		t.Fatalf("got %v", err)
	}
	if got := mustRead(t, jp); string(got) != string(before)+`{"v":1,"seq":99` {
		t.Fatal("journal was appended to after a torn tail")
	}
	if _, err := os.Stat(f.restore); !os.IsNotExist(err) {
		t.Fatal("restore must not start")
	}
}

func TestReceiptFieldEditRejected(t *testing.T) {
	f := newFixture(t)
	db := openSrc(t, f.src)
	write(t, db, 2)
	db.Close()
	backupOf(t, f)
	if _, err := Validate(context.Background(), OSOps(), f.plan); err != nil {
		t.Fatal(err)
	}
	rp := filepath.Join(f.root, "b1.receipt.json")
	orig := mustRead(t, rp)
	for name, edit := range map[string]func(string) string{
		"id":    func(s string) string { return strings.Replace(s, `"id":"b1"`, `"id":"zz"`, 1) },
		"later": func(s string) string { return strings.Replace(s, `"laterWrites":0`, `"laterWrites":5`, 1) },
		"mark":  func(s string) string { return strings.Replace(s, `"changeSeq":2`, `"changeSeq":9`, 1) },
	} {
		e := edit(string(orig))
		if e == string(orig) {
			t.Fatalf("%s: edit did not apply: %s", name, orig)
		}
		if err := os.WriteFile(rp, []byte(e), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadReceipt(f.root, "b1"); !errors.Is(err, ErrNoReceipt) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	if err := os.WriteFile(rp, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReceipt(f.root, "b1"); err != nil {
		t.Fatal(err)
	}
}

func TestAliasedDirectoriesRejected(t *testing.T) {
	f := newFixture(t)
	link := filepath.Join(filepath.Dir(f.src), "srclink")
	if err := os.Symlink(f.src, link); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Plan){
		"dotdot alias of source":   func(p *Plan) { p.BackupRoot = filepath.Join(p.SourceDir, "child", "..") },
		"symlink alias of source":  func(p *Plan) { p.BackupRoot = link },
		"under symlinked source":   func(p *Plan) { p.BackupRoot = filepath.Join(link, "bk") },
		"restore aliases backup":   func(p *Plan) { p.RestoreDir = filepath.Join(p.BackupRoot, "x", "..") },
		"restore under symlink":    func(p *Plan) { p.RestoreDir = filepath.Join(link, "restore") },
		"source inside backuproot": func(p *Plan) { p.BackupRoot = filepath.Dir(p.SourceDir) },
	} {
		p := f.plan
		mut(&p)
		if _, err := Backup(context.Background(), OSOps(), p); !errors.Is(err, ErrInvalidPlan) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.src, "child")); err == nil {
		t.Fatal("source tree was written")
	}
	ents, _ := os.ReadDir(f.src)
	for _, e := range ents {
		if strings.Contains(e.Name(), "journal") || strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("source polluted: %s", e.Name())
		}
	}
}
