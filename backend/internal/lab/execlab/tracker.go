package execlab

import (
	"sort"
	"sync"
	"time"
)

// Binding ties a session to its worktree branch and PR in the fake tracker.
type Binding struct {
	Session string `json:"session"`
	Branch  string `json:"branch"`
	PR      int    `json:"pr"`
	Head    string `json:"head"`
}

// Request is a unit of work that arrives while the controller may be down.
type Request struct {
	ID      int       `json:"id"`
	Session string    `json:"session"`
	At      time.Time `json:"at"`
}

// Tracker is the fake tracker: call counters, PR bindings and a request queue
// stamped by the virtual clock.
type Tracker struct {
	mu       sync.Mutex
	clock    *Clock
	calls    map[string]int
	bindings map[string]Binding
	queue    []Request
	nextID   int
}

func newTracker(c *Clock) *Tracker {
	return &Tracker{clock: c, calls: map[string]int{}, bindings: map[string]Binding{}}
}

// Call counts one external call of the given kind.
func (t *Tracker) Call(kind string) {
	t.mu.Lock()
	t.calls[kind]++
	t.mu.Unlock()
}

// Calls returns a copy of the call counters.
func (t *Tracker) Calls() map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]int, len(t.calls))
	for k, v := range t.calls {
		out[k] = v
	}
	return out
}

// Bind records a session binding.
func (t *Tracker) Bind(b Binding) {
	t.mu.Lock()
	t.bindings[b.Session] = b
	t.mu.Unlock()
}

// Bindings returns bindings sorted by session.
func (t *Tracker) Bindings() []Binding {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Binding, 0, len(t.bindings))
	for _, b := range t.bindings {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Session < out[j].Session })
	return out
}

// Enqueue adds a request at the current virtual time.
func (t *Tracker) Enqueue(session string) Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	r := Request{ID: t.nextID, Session: session, At: t.clock.Now()}
	t.queue = append(t.queue, r)
	return r
}

// Backlog returns the pending request count.
func (t *Tracker) Backlog() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.queue)
}

// Drain removes and returns all pending requests.
func (t *Tracker) Drain() []Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.queue
	t.queue = nil
	return out
}
