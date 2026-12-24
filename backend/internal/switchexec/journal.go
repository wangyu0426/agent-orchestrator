package switchexec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// JournalVersion is the executor journal format, independent of every other
// format. Predecessor readers stay registered.
const JournalVersion = 1

var (
	// ErrJournalCorrupt means a record failed its chain check.
	ErrJournalCorrupt = errors.New("switchexec: journal is corrupt")
	// ErrUnsupportedVersion means a newer journal format; it is not guessed at.
	ErrUnsupportedVersion = errors.New("switchexec: unsupported journal version")
)

// Journal events, in order.
const (
	EvBegun     = "begun"
	EvPreflight = "preflight"
	EvStopped   = "stopped"
	EvStaged    = "staged"
	EvSwapBegin = "swap_begin"
	EvSwapDone  = "swap_done"
	EvStarted   = "started"
	EvVerified  = "verified"
	EvHeld      = "held" // terminal success: admission is still held
	EvFailed    = "failed"
	EvRecovered = "recovered"
	EvInstalled = "installed"
	EvActivated = "activated"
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

func createJournal(path string) (*journal, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, ErrPlanUsed
		}
		return nil, err
	}
	return &journal{path: path}, f.Close()
}

// openJournal reads and verifies an existing journal. A torn tail fails
// closed: appending after it would bury the damage.
func openJournal(path string) (*journal, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	j := &journal{path: path}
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
		if r.Version != JournalVersion {
			return nil, fmt.Errorf("%w: %d", ErrUnsupportedVersion, r.Version)
		}
		if r.Seq != len(j.recs)+1 || r.Prev != prev || r.Hash != r.digest() {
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
	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, 0o600)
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

func (j *journal) has(event string) bool {
	for _, r := range j.recs {
		if r.Event == event {
			return true
		}
	}
	return false
}

func (j *journal) first(event string) (record, bool) {
	for _, r := range j.recs {
		if r.Event == event {
			return r, true
		}
	}
	return record{}, false
}

// stopped reports whether the journal recorded stopping the unit.
func (j *journal) stopped(unit string) bool {
	for _, r := range j.recs {
		if r.Event == EvStopped && r.Fields["unit"] == unit {
			return true
		}
	}
	return false
}
