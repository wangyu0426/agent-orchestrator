package workerquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const quotumPollInterval = 30 * time.Second

// Binding identifies a board-visible subscription and any model-group windows
// which apply in addition to the account-wide windows. Operators choose these
// explicitly because AO and Quotum expose different account and model IDs.
type Binding struct {
	SourceID      string                    `json:"sourceId"`
	ModelGroups   map[string][]string       `json:"modelGroups"`
	ReserveFloors map[string]float64        `json:"reserveFloors,omitempty"`
	Accounts      map[string]AccountBinding `json:"accounts,omitempty"`
}

// AccountBinding scopes a Quotum source, model groups, and reserve floors to
// one explicitly selected saved AO account.
type AccountBinding struct {
	SourceID      string              `json:"sourceId"`
	ModelGroups   map[string][]string `json:"modelGroups,omitempty"`
	ReserveFloors map[string]float64  `json:"reserveFloors,omitempty"`
}

type quotumCard struct {
	ID           string          `json:"id"`
	Provider     string          `json:"provider"`
	SuccessAt    int64           `json:"successAt"`
	StaleAfterMS int64           `json:"staleAfterMs"`
	Stale        *bool           `json:"stale"`
	Error        json.RawMessage `json:"error"`
	Windows      []struct {
		ID      string   `json:"id"`
		Label   string   `json:"label"`
		Used    *float64 `json:"used"`
		ResetAt int64    `json:"resetAt"`
	} `json:"windows"`
}

// Quotum reads the hub's board overview. It never invokes a measurement or
// login route. A shared cache coalesces simultaneous reads and bounds polling.
type Quotum struct {
	endpoint string
	cookie   *http.Cookie
	bindings map[domain.AgentHarness]Binding
	http     *http.Client
	mu       sync.Mutex
	next     time.Time
	cards    []quotumCard
	lastErr  error
}

var quotumProviders = map[domain.AgentHarness]string{
	domain.HarnessCodex: "codex", domain.HarnessClaudeCode: "claude", domain.HarnessAgy: "antigravity",
}

// NewQuotum connects the quota source to a configured dashboard and login.
func NewQuotum(base, board, session string, bindings map[domain.AgentHarness]Binding) (*Quotum, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid Quotum base URL")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || ip.IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return nil, errors.New("Quotum requires HTTPS or a loopback HTTP URL")
	}
	// Request cookies use only the name and value. Transport is checked above.
	cookie := &http.Cookie{
		Name: "quotum_session", Value: session, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
	if session == "" || cookie.Valid() != nil {
		return nil, errors.New("invalid Quotum session cookie value")
	}
	for harness, binding := range bindings {
		if quotumProviders[harness] == "" || (binding.SourceID == "" && len(binding.Accounts) == 0) {
			return nil, errors.New("Quotum binding requires a supported harness and a sourceId or account binding")
		}
		if binding.SourceID != "" {
			if err := validateBinding(harness, AccountBinding{
				SourceID: binding.SourceID, ModelGroups: binding.ModelGroups, ReserveFloors: binding.ReserveFloors,
			}); err != nil {
				return nil, err
			}
		} else if len(binding.ModelGroups) != 0 || len(binding.ReserveFloors) != 0 {
			return nil, errors.New("Quotum modelGroups and reserveFloors require a sourceId")
		}
		for accountID, accountBinding := range binding.Accounts {
			if accountID == "" || strings.TrimSpace(accountID) != accountID {
				return nil, errors.New("Quotum account bindings require non-empty trimmed account IDs")
			}
			if err := validateBinding(harness, accountBinding); err != nil {
				return nil, err
			}
		}
	}
	u = u.JoinPath("api", "overview")
	if board != "" {
		u.RawQuery = url.Values{"board": {board}}.Encode()
	}
	return &Quotum{endpoint: u.String(), cookie: cookie, bindings: bindings, http: &http.Client{
		Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

// Read returns the applicable windows from the cached board overview.
func (q *Quotum) Read(ctx context.Context, targets []Target) (map[Target][]Window, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	if !now.Before(q.next) {
		q.cards, q.lastErr = q.readOverview(ctx)
		if ctx.Err() == nil {
			q.next = now.Add(quotumPollInterval)
		}
	}
	result := make(map[Target][]Window, len(targets))
	for _, t := range targets {
		binding, ok := q.bindingForTarget(t)
		if !ok {
			continue
		}
		scoped := binding.ModelGroups[t.Model]
		if q.lastErr != nil {
			result[t] = unknownReserveWindows(binding.ReserveFloors, scoped)
			continue
		}
		found := false
		for _, card := range q.cards {
			if card.ID != binding.SourceID || card.Provider != quotumProviders[t.Harness] {
				continue
			}
			result[t] = card.windows(scoped, binding.ReserveFloors)
			result[t] = appendMissingReserveWindows(result[t], binding.ReserveFloors, scoped)
			// Ordinary quota selection treats unknown windows as eligible.
			// Scheduled intake requires a complete fresh observation, so
			// preserve missing required buckets as an unknown sentinel.
			if !card.hasRequiredWindows(t.Harness, scoped) {
				result[t] = append(result[t], Window{})
			}
			found = true
			break
		}
		if !found {
			result[t] = unknownReserveWindows(binding.ReserveFloors, scoped)
		}
	}
	if q.lastErr != nil && len(result) == 0 {
		return nil, q.lastErr
	}
	return result, q.lastErr
}

func (q *Quotum) bindingForTarget(target Target) (AccountBinding, bool) {
	binding, ok := q.bindings[target.Harness]
	if !ok {
		return AccountBinding{}, false
	}
	if target.Account != "" {
		account, found := binding.Accounts[target.Account]
		return account, found
	}
	if binding.SourceID == "" {
		return AccountBinding{}, false
	}
	return AccountBinding{
		SourceID: binding.SourceID, ModelGroups: binding.ModelGroups, ReserveFloors: binding.ReserveFloors,
	}, true
}

func (q *Quotum) hasTargetBinding(target Target) bool {
	_, ok := q.bindingForTarget(target)
	return ok
}

func validateBinding(harness domain.AgentHarness, binding AccountBinding) error {
	if quotumProviders[harness] == "" || binding.SourceID == "" {
		return errors.New("Quotum account binding requires a supported harness and sourceId")
	}
	for bucketID, floor := range binding.ReserveFloors {
		if bucketID == "" || strings.TrimSpace(bucketID) != bucketID || floor < 0 || floor > 100 ||
			math.IsNaN(floor) || math.IsInf(floor, 0) {
			return errors.New("Quotum reserveFloors require non-empty bucket IDs and remaining percentages from 0 to 100")
		}
		if appliesToModel(bucketID, "", nil) {
			continue
		}
		mapped := false
		for _, buckets := range binding.ModelGroups {
			for _, mappedBucket := range buckets {
				if mappedBucket == bucketID {
					mapped = true
					break
				}
			}
			if mapped {
				break
			}
		}
		if !mapped {
			return errors.New("Quotum reserveFloors bucket must be account-wide or mapped in modelGroups")
		}
	}
	return nil
}

func (q *Quotum) readOverview(ctx context.Context) ([]quotumCard, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.endpoint, http.NoBody)
	if err != nil {
		return nil, errors.New("invalid Quotum overview request")
	}
	req.AddCookie(q.cookie)
	res, err := q.http.Do(req)
	if err != nil {
		return nil, errors.New("Quotum overview unreachable")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Quotum overview returned HTTP %d", res.StatusCode)
	}
	var snapshot struct {
		Sources []quotumCard `json:"sources"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&snapshot); err != nil || snapshot.Sources == nil {
		return nil, errors.New("invalid Quotum overview response")
	}
	return snapshot.Sources, nil
}

func (c quotumCard) windows(scoped []string, reserveFloors map[string]float64) []Window {
	if c.Stale == nil || *c.Stale || (len(c.Error) > 0 && string(c.Error) != "null") ||
		c.SuccessAt <= 0 || c.StaleAfterMS <= 0 || c.StaleAfterMS > int64((24*time.Hour)/time.Millisecond) {
		return unknownReserveWindows(reserveFloors, scoped)
	}
	var result []Window
	for _, w := range c.Windows {
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 || !appliesToModel(w.ID, w.Label, scoped) {
			continue
		}
		window := Window{
			BucketID: w.ID, ObservedAt: time.UnixMilli(c.SuccessAt),
			ValidUntil: time.UnixMilli(c.SuccessAt + c.StaleAfterMS),
			Exhausted:  *w.Used == 100, Remaining: 100 - *w.Used, RemainingKnown: true,
		}
		if floor, ok := reserveFloors[w.ID]; ok {
			window.ReserveFloor = floor
			window.HasReserveFloor = true
		}
		if w.ResetAt > 0 {
			window.ResetAt = time.UnixMilli(w.ResetAt)
		}
		result = append(result, window)
	}
	return result
}

func unknownReserveWindows(floors map[string]float64, scoped []string) []Window {
	var windows []Window
	for bucketID, floor := range floors {
		if !appliesToModel(bucketID, "", scoped) {
			continue
		}
		windows = append(windows, Window{BucketID: bucketID, ReserveFloor: floor, HasReserveFloor: true})
	}
	return windows
}

func appendMissingReserveWindows(windows []Window, floors map[string]float64, scoped []string) []Window {
	seen := make(map[string]bool, len(windows))
	for _, window := range windows {
		if window.BucketID != "" {
			seen[window.BucketID] = true
		}
	}
	for _, missing := range unknownReserveWindows(floors, scoped) {
		if !seen[missing.BucketID] {
			windows = append(windows, missing)
		}
	}
	return windows
}

func (c quotumCard) hasRequiredWindows(harness domain.AgentHarness, scoped []string) bool {
	required := append([]string(nil), scoped...)
	switch harness {
	case domain.HarnessCodex, domain.HarnessClaudeCode:
		required = append(required, "session", "weekly")
	case domain.HarnessAgy:
		// A model-group binding must enumerate all applicable AGY buckets.
		if len(scoped) == 0 {
			return false
		}
	default:
		return false
	}
	valid := make(map[string]bool, len(c.Windows))
	for _, w := range c.Windows {
		if !appliesToModel(w.ID, w.Label, scoped) {
			continue
		}
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 {
			return false
		}
		valid[w.ID] = true
	}
	for _, id := range required {
		if !valid[id] {
			return false
		}
	}
	return true
}

func appliesToModel(id, label string, scoped []string) bool {
	if !strings.Contains(id, ":") && label == "" && (id == "session" || id == "weekly" || id == "window" || strings.HasPrefix(id, "window-")) {
		return true
	}
	for _, windowID := range scoped {
		if id == windowID {
			return true
		}
	}
	return false
}
