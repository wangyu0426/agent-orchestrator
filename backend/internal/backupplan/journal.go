package backupplan

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// JournalVersion is the current journal format version. It is independent of
// the database schema version.
const JournalVersion = 1

var (
	// ErrUnsupportedVersion means the journal was written by a newer format.
	ErrUnsupportedVersion = errors.New("backupplan: unsupported journal version")
	// ErrJournalCorrupt means a record failed its chain check.
	ErrJournalCorrupt = errors.New("backupplan: journal is corrupt")
	// ErrJournalIncomplete means the journal ends in a torn record or has no
	// terminal record; the plan it describes is not complete.
	ErrJournalIncomplete = errors.New("backupplan: journal is incomplete")
	// ErrJournalTorn is the torn-tail case of ErrJournalIncomplete: bytes
	// follow the last valid record. Appending after it would corrupt the
	// journal, so callers must fail closed.
	ErrJournalTorn = errors.New("backupplan: journal has a torn tail")
)

// Journal event names.
const (
	EventPlanned   = "planned"
	EventSnapshot  = "snapshot"
	EventSidecar   = "sidecar"
	EventRetained  = "retained"
	EventCommitted = "committed"
	EventRestored  = "restored"
	EventReceipt   = "receipt"
	EventFailed    = "failed"
)

// Record is one journal line. Prev chains each record to its predecessor so a
// torn or edited journal is detected.
type Record struct {
	Version int               `json:"v"`
	Seq     int               `json:"seq"`
	Event   string            `json:"event"`
	Fields  map[string]string `json:"fields,omitempty"`
	Prev    string            `json:"prev"`
	Hash    string            `json:"hash"`
}

func (r Record) digest() string {
	c := r
	c.Hash = ""
	b, _ := json.Marshal(c) // map keys are sorted, so this is canonical
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Journal is an append-only, fsynced plan journal.
type Journal struct {
	ops  Ops
	path string
	seq  int
	prev string
}

// OpenJournal creates a new journal file. It fails if the file exists.
func OpenJournal(ops Ops, path string) (*Journal, error) {
	f, err := ops.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return &Journal{ops: ops, path: path}, nil
}

// Append durably adds a record.
func (j *Journal) Append(event string, fields map[string]string) error {
	r := Record{Version: JournalVersion, Seq: j.seq + 1, Event: event, Fields: fields, Prev: j.prev}
	r.Hash = r.digest()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := j.ops.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, 0o600)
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
	j.seq, j.prev = r.Seq, r.Hash
	return nil
}

// decoders maps a journal version to its reader. Predecessor versions stay
// registered when a new version is added; none may be removed while a backup
// written by it is retained.
var decoders = map[int]func([]byte) (Record, error){
	1: decodeV1,
}

func decodeV1(line []byte) (Record, error) {
	var r Record
	if err := json.Unmarshal(line, &r); err != nil {
		return Record{}, err
	}
	return r, nil
}

// ReadJournal reads and verifies a journal. A torn final line or a journal
// whose last record is not terminal returns the records read so far together
// with ErrJournalIncomplete.
func ReadJournal(data []byte) ([]Record, error) {
	var out []Record
	prev := ""
	torn := len(data) > 0 && data[len(data)-1] != '\n'
	lines := bytes.Split(data, []byte("\n"))
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var head struct {
			V int `json:"v"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			if torn && i == len(lines)-1 {
				return out, fmt.Errorf("%w: %w", ErrJournalIncomplete, ErrJournalTorn)
			}
			return out, fmt.Errorf("%w: %w", ErrJournalCorrupt, err)
		}
		dec, ok := decoders[head.V]
		if !ok {
			return out, fmt.Errorf("%w: %d", ErrUnsupportedVersion, head.V)
		}
		r, err := dec(line)
		if err != nil {
			return out, fmt.Errorf("%w: %w", ErrJournalCorrupt, err)
		}
		if r.Seq != len(out)+1 || r.Prev != prev || r.Hash != r.digest() {
			return out, ErrJournalCorrupt
		}
		prev = r.Hash
		out = append(out, r)
	}
	if torn {
		return out, fmt.Errorf("%w: %w", ErrJournalIncomplete, ErrJournalTorn)
	}
	if len(out) == 0 || !terminal(out[len(out)-1].Event) {
		return out, ErrJournalIncomplete
	}
	return out, nil
}

func terminal(event string) bool { return event == EventReceipt || event == EventFailed }
