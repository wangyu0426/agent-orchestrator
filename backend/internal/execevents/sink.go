package execevents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Limits bound the diagnostic log by both size and age. Defaults follow the
// proposed 7 days / 100 MiB per unit.
type Limits struct {
	MaxBytes    int64
	MaxAge      time.Duration
	SegmentSize int64
	// ReserveBytes is free space that diagnostics must never consume.
	ReserveBytes int64
}

// DefaultLimits are the proposed-for-review retention bounds.
var DefaultLimits = Limits{
	MaxBytes:     100 << 20,
	MaxAge:       7 * 24 * time.Hour,
	SegmentSize:  4 << 20,
	ReserveBytes: 16 << 20,
}

// ErrExportDisabled is returned when export is switched off.
var ErrExportDisabled = errors.New("execevents: export disabled")

// ErrNoSpace is returned when the log refuses a write to protect reserved
// recovery space or because the disk is full.
var ErrNoSpace = errors.New("execevents: no space for diagnostics")

// ErrEventTooLarge is returned for an event whose encoding exceeds SegmentSize.
var ErrEventTooLarge = errors.New("execevents: event exceeds segment size")

// Stats are the sink's own counters. They are the "dropped telemetry" signal.
type Stats struct {
	Written, Dropped, DisabledDrops, FullDrops, Redacted, Pruned, Oversized uint64
}

// Sink writes sanitized events as JSON lines into rotating segments in one
// directory. The directory must hold only diagnostic segments (execevents-*.jsonl);
// recovery evidence lives elsewhere and is never touched here.
type Sink struct {
	dir      string
	remove   func(string) error
	lim      Limits
	now      func() time.Time
	free     func(dir string) (int64, error)
	disabled atomic.Bool

	mu     sync.Mutex
	seq    int
	file   *os.File
	size   int64
	opened time.Time

	written, dropped, disabledDrops, fullDrops, redacted, pruned, oversized atomic.Uint64
}

// SinkOption customizes a Sink, mainly for tests.
type SinkOption func(*Sink)

// WithClock overrides the time source.
func WithClock(now func() time.Time) SinkOption { return func(s *Sink) { s.now = now } }

// WithFreeSpace overrides the free-space probe. A nil probe disables the
// reserve check and is meant for tests only; a probe that errors drops events.
func WithFreeSpace(f func(dir string) (int64, error)) SinkOption {
	return func(s *Sink) { s.free = f }
}

// OpenSink creates dir if needed and opens a sink on it.
func OpenSink(dir string, lim Limits, opts ...SinkOption) (*Sink, error) {
	if lim.MaxBytes <= 0 || lim.SegmentSize <= 0 || lim.MaxAge <= 0 {
		return nil, errors.New("execevents: limits must be positive")
	}
	if lim.SegmentSize > lim.MaxBytes {
		return nil, errors.New("execevents: SegmentSize must not exceed MaxBytes")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Sink{dir: dir, lim: lim, now: time.Now, free: freeBytes, remove: os.Remove}
	for _, o := range opts {
		o(s)
	}
	segs, _ := s.segments()
	if n := len(segs); n > 0 {
		if _, err := fmt.Sscanf(strings.TrimSuffix(strings.TrimPrefix(segs[n-1].name, "execevents-"), ".jsonl"), "%d", &s.seq); err != nil {
			s.seq = n
		}
	}
	return s, nil
}

// SetExportEnabled turns diagnostic export on or off. Disabling only stops new
// writes; it prunes nothing and changes no decision.
func (s *Sink) SetExportEnabled(on bool) { s.disabled.Store(!on) }

// Stats returns a snapshot of the counters.
func (s *Sink) Stats() Stats {
	return Stats{s.written.Load(), s.dropped.Load(), s.disabledDrops.Load(),
		s.fullDrops.Load(), s.redacted.Load(), s.pruned.Load(), s.oversized.Load()}
}

// Emit records e. It never blocks a decision: any failure is counted and
// returned for the caller to ignore.
func (s *Sink) Emit(e Event) error {
	if s.disabled.Load() {
		s.disabledDrops.Add(1)
		s.dropped.Add(1)
		return ErrExportDisabled
	}
	e, n := Sanitize(e)
	s.redacted.Add(uint64(max(n, 0))) //nolint:gosec // n is a non-negative count
	if e.Time.IsZero() || e.Time.Year() < 2000 {
		e.Time = s.now().UTC()
	}
	b, err := json.Marshal(e)
	if err != nil {
		s.dropped.Add(1)
		return err
	}
	b = append(b, '\n')
	if int64(len(b)) > s.lim.SegmentSize {
		// An event that cannot fit one segment can never honor the bounds.
		s.dropped.Add(1)
		s.oversized.Add(1)
		return ErrEventTooLarge
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.free != nil {
		// Unknown free space is treated as no space: drop rather than risk
		// consuming the recovery reserve.
		if free, ferr := s.free(s.dir); ferr != nil || free-int64(len(b)) < s.lim.ReserveBytes {
			s.fullDrops.Add(1)
			s.dropped.Add(1)
			return ErrNoSpace
		}
	}
	if s.file != nil && s.now().Sub(s.opened) >= s.lim.MaxAge {
		if err := s.rotateLocked(); err != nil {
			s.dropped.Add(1)
			return err
		}
	}
	if s.file == nil || s.size+int64(len(b)) > s.lim.SegmentSize {
		if err := s.rotateLocked(); err != nil {
			s.dropped.Add(1)
			return err
		}
	}
	n2, err := s.file.Write(b)
	s.size += int64(n2)
	if err != nil {
		s.dropped.Add(1)
		// A failed write may leave a torn line; start a fresh segment next time.
		_ = s.file.Close()
		s.file = nil
		if errors.Is(err, os.ErrClosed) {
			return err
		}
		s.fullDrops.Add(1)
		return fmt.Errorf("%w: %w", ErrNoSpace, err)
	}
	s.written.Add(1)
	return nil
}

// Close closes the active segment.
func (s *Sink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

type segment struct {
	name string
	path string
	size int64
	mod  time.Time
}

func (s *Sink) segments() ([]segment, error) {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []segment
	for _, de := range ents {
		n := de.Name()
		if de.IsDir() || !strings.HasPrefix(n, "execevents-") || !strings.HasSuffix(n, ".jsonl") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		out = append(out, segment{n, filepath.Join(s.dir, n), info.Size(), info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func (s *Sink) rotateLocked() error {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if err := s.pruneLocked(); err != nil {
		return err
	}
	s.seq++
	name := filepath.Join(s.dir, fmt.Sprintf("execevents-%012d.jsonl", s.seq))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	s.file, s.size, s.opened = f, 0, s.now()
	return nil
}

// pruneLocked removes only diagnostic segments that are past MaxAge, then the
// oldest until the total fits MaxBytes including the segment about to be made.
// A segment that cannot be removed stays in the total; if the cap cannot be met
// it returns ErrNoSpace so no new segment is opened.
func (s *Sink) pruneLocked() error {
	segs, err := s.segments()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoSpace, err)
	}
	cutoff := s.now().Add(-s.lim.MaxAge)
	var keep []segment
	for _, sg := range segs {
		if sg.mod.Before(cutoff) && s.remove(sg.path) == nil {
			s.pruned.Add(1)
			continue
		}
		keep = append(keep, sg)
	}
	var total int64
	for _, sg := range keep {
		total += sg.size
	}
	var stuck []segment
	for _, sg := range keep {
		if total+s.lim.SegmentSize <= s.lim.MaxBytes {
			break
		}
		if s.remove(sg.path) == nil {
			s.pruned.Add(1)
			total -= sg.size
		} else {
			stuck = append(stuck, sg)
		}
	}
	if total+s.lim.SegmentSize > s.lim.MaxBytes && len(stuck) > 0 {
		s.fullDrops.Add(1)
		return fmt.Errorf("%w: cannot prune diagnostic segments", ErrNoSpace)
	}
	return nil
}

// ReadAll returns every well-formed event in order, skipping torn or unknown
// lines. Unknown fields are ignored so an older reader reads newer records.
func ReadAll(dir string) ([]Event, error) {
	s := &Sink{dir: dir}
	segs, err := s.segments()
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, sg := range segs {
		b, err := os.ReadFile(sg.path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			var e Event
			if line == "" || json.Unmarshal([]byte(line), &e) != nil || e.Kind == "" {
				continue
			}
			out = append(out, e)
		}
	}
	return out, nil
}
