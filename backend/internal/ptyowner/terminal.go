package ptyowner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
)

var (
	// ErrStaleAttachment means input came from an attachment generation that is
	// no longer current.
	ErrStaleAttachment = errors.New("attachment generation is stale")
	// ErrLostAttach means the attachment dropped mid-write; how much arrived is unknown.
	ErrLostAttach = errors.New("attachment was lost")
	// ErrDuplicate means the message id was already delivered.
	ErrDuplicate = errors.New("message was already delivered")
	// ErrUnresolved means an earlier message may be partly delivered. Nothing
	// further is written until Resolve says what to do.
	ErrUnresolved = errors.New("earlier message delivery is unresolved")
	// ErrPartialWrite means the text frame was cut short.
	ErrPartialWrite = errors.New("text frame was partly written")
	// ErrEnterPending means the text arrived but the Enter frame did not.
	ErrEnterPending = errors.New("text delivered, enter frame pending")
)

// enter is the separate submit frame.
var enter = []byte{'\r'}

// Guard names the authority a frame is written under.
type Guard struct {
	Generation uint64
	Fence      bootepoch.Fence
}

// FrameWriter writes one frame to the terminal. The write must be guarded: the
// implementation compares g.Fence with the host's current controller epoch
// atomically with the write and returns bootepoch.ErrStaleEpoch with n == 0 if
// a newer controller has taken over, so a controller fenced after Admit cannot
// type. A short count with an error means exactly that many bytes were accepted.
type FrameWriter interface {
	WriteFrame(ctx context.Context, g Guard, p []byte) (int, error)
}

// Attachment is a read-only view: a generation plus replayed output. Holding
// one grants no write, and creating one never writes.
type Attachment struct {
	Generation uint64
	Replay     []byte
}

type delivery int

const (
	deliveryNone      delivery = iota
	deliveryText               // text frame fully written, Enter not yet
	deliveryAmbiguous          // text partly written or attach lost
)

type pending struct {
	id      string
	state   delivery
	written int
}

// Terminal serializes attach and input for one launch.
type Terminal struct {
	launch Launch
	gate   Admitter
	probe  Prober
	w      FrameWriter

	mu       sync.Mutex
	gen      uint64
	pending  *pending
	done     map[string]bool
	activity time.Time
}

// NewTerminal returns a terminal for launch l. Input needs l to verify Owned.
func NewTerminal(l Launch, gate Admitter, probe Prober, w FrameWriter) *Terminal {
	return &Terminal{launch: l, gate: gate, probe: probe, w: w, done: map[string]bool{}}
}

// Attach supersedes earlier attachments and returns replay output. It never
// writes: reconnecting types nothing.
func (t *Terminal) Attach(replay []byte) Attachment {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gen++
	return Attachment{Generation: t.gen, Replay: append([]byte(nil), replay...)}
}

// Output records terminal output for activity. Replayed output and output
// seen through a superseded attachment are not fresh activity.
func (t *Terminal) Output(a Attachment, replayed bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if replayed || a.Generation != t.gen {
		return
	}
	t.activity = now
}

// LastActivity is the last live output time; reconnecting does not reset it.
func (t *Terminal) LastActivity() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.activity
}

func (t *Terminal) admit(ctx context.Context, a Attachment) error {
	if a.Generation != t.gen {
		return fmt.Errorf("%w: have %d, current %d", ErrStaleAttachment, a.Generation, t.gen)
	}
	return RequireOwned(ctx, t.gate, t.probe, t.launch, bootepoch.ActionSend)
}

// Send writes text and then a separate Enter frame. It never retries: a
// failure leaves the message unresolved and a later Send of any message is held
// until Resolve, so no message is typed twice.
func (t *Terminal) Send(ctx context.Context, a Attachment, id, text string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done[id] {
		return ErrDuplicate
	}
	if t.pending != nil {
		return fmt.Errorf("%w: %s", ErrUnresolved, t.pending.id)
	}
	if err := t.admit(ctx, a); err != nil {
		return err
	}
	if text != "" {
		n, err := t.w.WriteFrame(ctx, Guard{Generation: a.Generation, Fence: t.launch.Fence}, []byte(text))
		if err != nil || n != len(text) {
			if err == nil {
				err = ErrPartialWrite
			}
			if n == 0 && !errors.Is(err, ErrLostAttach) {
				return err // nothing was accepted: safe for the caller to retry
			}
			t.pending = &pending{id: id, state: deliveryAmbiguous, written: n}
			return fmt.Errorf("%w: %d of %d bytes: %w", ErrPartialWrite, n, len(text), err)
		}
	}
	return t.sendEnter(ctx, a, id)
}

func (t *Terminal) sendEnter(ctx context.Context, a Attachment, id string) error {
	n, err := t.w.WriteFrame(ctx, Guard{Generation: a.Generation, Fence: t.launch.Fence}, enter)
	if err != nil || n != len(enter) {
		if err == nil {
			err = ErrPartialWrite
		}
		state := deliveryAmbiguous // the carriage return may already have reached the PTY
		if n == 0 && !errors.Is(err, ErrLostAttach) {
			state = deliveryText // nothing was accepted, so Enter alone may be retried
		}
		t.pending = &pending{id: id, state: state}
		return fmt.Errorf("%w: %w", ErrEnterPending, err)
	}
	t.pending = nil
	t.done[id] = true
	return nil
}

// FinishEnter sends only the Enter frame for a message whose text was fully
// delivered. It never resends text.
func (t *Terminal) FinishEnter(ctx context.Context, a Attachment, id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil || t.pending.id != id || t.pending.state != deliveryText {
		return fmt.Errorf("%w: no text-delivered message %q", ErrUnresolved, id)
	}
	if err := t.admit(ctx, a); err != nil {
		return err
	}
	return t.sendEnter(ctx, a, id)
}

// Resolve clears an unresolved message once a person or fresh evidence has
// settled it. delivered marks the id done so it is never sent again; otherwise
// the id may be sent anew.
func (t *Terminal) Resolve(id string, delivered bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil || t.pending.id != id {
		return fmt.Errorf("%w: nothing pending for %q", ErrUnresolved, id)
	}
	t.pending = nil
	if delivered {
		t.done[id] = true
	}
	return nil
}
