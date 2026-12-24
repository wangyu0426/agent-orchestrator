package verifyexec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// JournalVersion is this verifier's journal format. A journal written by a newer
// format is never guessed at: it blocks.
const JournalVersion = 1

var (
	// ErrJournalCorrupt means a record failed its chain check or the tail is torn.
	ErrJournalCorrupt = errors.New("verifyexec: journal is corrupt")
	// ErrUnsupportedVersion means the journal was written by a newer verifier.
	ErrUnsupportedVersion = errors.New("verifyexec: unsupported journal version")
)

// Journal events.
const (
	evVerified     = "verified"       // healthy receipt
	evHeld         = "held"           // failing status, with codes
	evRollbackBeg  = "rollback_begin" // intent, before any unit stops
	evRollbackDone = "rollback_done"
	evRollbackFail = "rollback_failed"
	evResumeBegin  = "resume_begin"
	evResumed      = "resumed"
)

type record struct {
	Version int               `json:"v"`
	Seq     int               `json:"seq"`
	Event   string            `json:"event"`
	Fields  map[string]string `json:"fields,omitempty"`
	Prev    string            `json:"prev"`
	Hash    string            `json:"hash"`
}

func (r record) digest() string {
	r.Hash = ""
	b, _ := json.Marshal(r)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type journal struct {
	path string
	recs []record
}

// openJournal reads and verifies a journal; a missing file is an empty one that
// the first append creates.
func openJournal(path string) (*journal, error) {
	j := &journal{path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		return nil, fmt.Errorf("%w: torn tail", ErrJournalCorrupt)
	}
	prev := ""
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrJournalCorrupt, err)
		}
		if r.Version > JournalVersion {
			return nil, fmt.Errorf("%w: %d", ErrUnsupportedVersion, r.Version)
		}
		if r.Version != JournalVersion || r.Seq != len(j.recs)+1 || r.Prev != prev || r.Hash != r.digest() {
			return nil, ErrJournalCorrupt
		}
		prev = r.Hash
		j.recs = append(j.recs, r)
	}
	return j, nil
}

func (j *journal) append(event string, fields map[string]string) error {
	r := record{Version: JournalVersion, Seq: len(j.recs) + 1, Event: event, Fields: fields}
	if n := len(j.recs); n > 0 {
		r.Prev = j.recs[n-1].Hash
	}
	r.Hash = r.digest()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	j.recs = append(j.recs, r)
	return nil
}

func (j *journal) last(event string) (record, bool) {
	for i := len(j.recs) - 1; i >= 0; i-- {
		if j.recs[i].Event == event {
			return j.recs[i], true
		}
	}
	return record{}, false
}

func (j *journal) has(event string) bool { _, ok := j.last(event); return ok }

// usedNonce reports whether an authorization nonce was already consumed.
func (j *journal) usedNonce(action, nonce string) bool {
	for _, r := range j.recs {
		if r.Fields["action"] == action && r.Fields["nonce"] == nonce {
			return true
		}
	}
	return false
}
