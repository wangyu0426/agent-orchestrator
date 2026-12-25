package store_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	sessionUpdate  = regexp.MustCompile(`(?is)\bUPDATE\s+sessions\s+SET\b(.*?)(\bWHERE\b.*)?$`)
	sessionUpsert  = regexp.MustCompile(`(?is)\b(?:REPLACE\s+INTO\s+sessions\b|INTO\s+sessions\b.*\bDO\s+UPDATE\b)`)
	setsTerminated = regexp.MustCompile(`(?i)\bis_terminated\s*=`)
	// A hidden prepared task is claimed once, on its own flag.
	fencedWrite = regexp.MustCompile(`(?i)\brevision\s*=|\bis_task_preparation\s*=\s*1\b`)
	sqlComment  = regexp.MustCompile(`(?m)--.*$`)
	goRawString = regexp.MustCompile("(?s)`[^`]*`|\"(?:[^\"\\\\\n]|\\\\.)*\"")
)

// unconditionalSessionWrite reports whether a statement can end or revive a
// session from an outdated read. Every whole-row write sets is_terminated.
func unconditionalSessionWrite(statement string) bool {
	statement = sqlComment.ReplaceAllString(statement, "")
	if sessionUpsert.MatchString(statement) {
		return true
	}
	update := sessionUpdate.FindStringSubmatch(statement)
	return update != nil && setsTerminated.MatchString(update[1]) && !fencedWrite.MatchString(update[2])
}

// TestNoUnconditionalWholeRowSessionWrite keeps the write that lost other
// writers' facts from coming back. If it fails, write only the columns you own
// or go through Store.UpdateSession; see "Who writes session facts" in
// docs/architecture.md.
func TestNoUnconditionalWholeRowSessionWrite(t *testing.T) {
	for statement, want := range map[string]bool{
		"UPDATE sessions SET model = ?, is_terminated = ? WHERE id = ?":                  true,
		"UPDATE sessions SET is_terminated = 0":                                          true,
		"UPDATE sessions SET is_terminated = ? WHERE id = ? AND revision = ?":            false,
		"UPDATE sessions SET model = ? WHERE id = ? AND is_terminated = 0":               false,
		"INSERT INTO sessions (id) VALUES (?) ON CONFLICT (id) DO UPDATE SET model = ''": true,
	} {
		if got := unconditionalSessionWrite(statement); got != want {
			t.Fatalf("unconditionalSessionWrite(%q) = %v", statement, got)
		}
	}

	read := func(pattern string) map[string]string {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) == 0 {
			t.Fatalf("%s: %d files, err=%v", pattern, len(paths), err)
		}
		files := map[string]string{}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			files[path] = string(body)
		}
		return files
	}
	for path, body := range read("../queries/*.sql") {
		for _, statement := range strings.Split(body, "-- name:") {
			if unconditionalSessionWrite(statement) {
				t.Errorf("%s writes sessions without a revision check: %s", path, strings.SplitN(statement, "\n", 2)[0])
			}
		}
	}
	callers := 0
	for path, body := range read("*.go") {
		for _, literal := range goRawString.FindAllString(body, -1) {
			if unconditionalSessionWrite(strings.Trim(literal, "`\"")) {
				t.Errorf("%s writes sessions without a revision check: %s", path, literal)
			}
		}
		// One function maps a record to the row, so one place decides which
		// revision a write is checked against.
		callers += strings.Count(body, ".UpdateSession(")
	}
	if callers != 1 {
		t.Errorf("gen UpdateSession is called %d times, want only updateSessionRow", callers)
	}
}
