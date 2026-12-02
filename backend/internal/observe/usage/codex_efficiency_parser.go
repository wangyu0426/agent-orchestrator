package usage

import (
	"encoding/json"
	"math"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type codexEfficiencyCursor struct {
	Offset     int64
	Anchor     string
	Discarding bool
	NativeID   string
	TurnID     string
	Model      string
	Effort     string
	At         time.Time
	Usage      codexEfficiencyWatermark `json:"-"`
}

type codexEfficiencyWatermark struct {
	At               time.Time
	Baseline         *codexEfficiencyCounters
	BaselineVerified bool
}

type codexEfficiencyCounters struct {
	Input     *int64 `json:"input_tokens"`
	Cached    *int64 `json:"cached_input_tokens"`
	Output    *int64 `json:"output_tokens"`
	Reasoning *int64 `json:"reasoning_output_tokens"`
	Total     *int64 `json:"total_tokens"`
}

func (c *codexEfficiencyCounters) valid() bool {
	return c != nil && c.Input != nil && c.Output != nil &&
		*c.Input >= 0 && *c.Output >= 0 && *c.Input <= math.MaxInt64-*c.Output &&
		withinCodexCounter(c.Cached, *c.Input) && withinCodexCounter(c.Reasoning, *c.Output) &&
		(c.Total == nil || *c.Total == *c.Input+*c.Output)
}

func withinCodexCounter(value *int64, upper int64) bool {
	return value == nil || (*value >= 0 && *value <= upper)
}

func codexEfficiencyDelta(current, base *codexEfficiencyCounters) *codexEfficiencyCounters {
	return &codexEfficiencyCounters{
		Input: counterDifference(current.Input, base.Input), Cached: counterDifference(current.Cached, base.Cached),
		Output: counterDifference(current.Output, base.Output), Reasoning: counterDifference(current.Reasoning, base.Reasoning),
	}
}

func counterDifference(current, previous *int64) *int64 {
	if current == nil || previous == nil {
		return nil
	}
	diff := *current - *previous
	return &diff
}

type codexEfficiencyBatch struct {
	events    []domain.CodexEfficiencyEvent
	snapshots []domain.CodexQuotaSnapshot
}

func (b *codexEfficiencyBatch) gap(state *codexEfficiencyCursor, evidence string) {
	if state.At.IsZero() {
		return
	}
	event := state.event("gap", state.At)
	event.Key = stableSourceEventKey("codex-efficiency-gap", state.NativeID, state.At.Format(time.RFC3339Nano), evidence)
	b.events = append(b.events, event)
}

func (s *codexEfficiencyCursor) event(kind string, at time.Time) domain.CodexEfficiencyEvent {
	return domain.CodexEfficiencyEvent{
		NativeID: s.NativeID, TurnID: s.TurnID, Model: s.Model, Effort: s.Effort, Kind: kind, At: at,
	}
}

type codexEfficiencyPayload struct {
	Type       string          `json:"type"`
	TurnID     string          `json:"turn_id"`
	Model      string          `json:"model"`
	Effort     string          `json:"effort"`
	ToModel    string          `json:"to_model"`
	DurationMS *int64          `json:"duration_ms"`
	Info       json.RawMessage `json:"info"`
	RateLimits json.RawMessage `json:"rate_limits"`
}

type codexEfficiencyInfo struct {
	Total         *codexEfficiencyCounters `json:"total_token_usage"`
	Last          *codexEfficiencyCounters `json:"last_token_usage"`
	ContextWindow int64                    `json:"model_context_window"`
}

type codexEfficiencyWindow struct {
	Percent *float64 `json:"used_percent"`
	Minutes *int64   `json:"window_minutes"`
	Reset   *int64   `json:"resets_at"`
}

func parseCodexEfficiencyRecord(state *codexEfficiencyCursor, record jsonlRecord, batch *codexEfficiencyBatch) {
	var envelope codexEnvelope
	if json.Unmarshal(record.Data, &envelope) != nil {
		batch.gap(state, stableSourceEventKey(string(record.Data)))
		return
	}
	if envelope.Type != "event_msg" && envelope.Type != "turn_context" {
		return
	}
	var payload codexEfficiencyPayload
	if json.Unmarshal(envelope.Payload, &payload) != nil {
		batch.gap(state, stableSourceEventKey(string(envelope.Payload)))
		return
	}
	at := parseUsageTimestamp(envelope.Timestamp)
	if at.IsZero() {
		batch.gap(state, stableSourceEventKey(string(envelope.Payload)))
		return
	}
	if at.Before(state.At) {
		// A writer may copy earlier records during resume. Keep the current
		// turn and cumulative baseline when that prefix is encountered again.
		return
	}
	state.At = at
	if envelope.Type == "turn_context" {
		state.TurnID = codexEfficiencyIdentifier(payload.TurnID)
		state.Model = codexEfficiencyIdentifier(payload.Model)
		state.Effort = codexEfficiencyIdentifier(payload.Effort)
		if state.TurnID != "" && (state.Model != "" || state.Effort != "") {
			event := state.event("configured", at)
			event.Key = stableSourceEventKey("codex-efficiency-configuration", state.NativeID, state.TurnID,
				state.Model, state.Effort, at.Format(time.RFC3339Nano))
			batch.events = append(batch.events, event)
		}
		return
	}
	switch payload.Type {
	case "model_reroute":
		// Reroutes report the served model and can omit the configured effort.
		state.Model = codexEfficiencyIdentifier(payload.ToModel)
		if payload.Effort != "" {
			state.Effort = codexEfficiencyIdentifier(payload.Effort)
		}
	case "task_started", "task_complete", "turn_aborted":
		parseCodexEfficiencyBoundary(state, payload, at, batch)
	case "token_count":
		appendCodexQuotaSnapshots(payload, at, batch)
		parseCodexEfficiencyTokens(state, payload, at, batch)
	}
}

func parseCodexEfficiencyBoundary(state *codexEfficiencyCursor, payload codexEfficiencyPayload, at time.Time, batch *codexEfficiencyBatch) {
	turn := codexEfficiencyIdentifier(payload.TurnID)
	if turn == "" {
		batch.gap(state, payload.Type)
		return
	}
	if payload.Type == "task_started" && turn != state.TurnID {
		state.TurnID, state.Model, state.Effort = turn, "", ""
	}
	kind := "started"
	switch payload.Type {
	case "task_complete":
		kind = "completed"
	case "turn_aborted":
		kind = "interrupted"
	}
	event := state.event(kind, at)
	event.TurnID = turn
	if turn != state.TurnID {
		event.Model, event.Effort = "", ""
	}
	if payload.DurationMS != nil && *payload.DurationMS >= 0 {
		event.Duration = payload.DurationMS
	}
	event.Key = stableSourceEventKey("codex-efficiency-boundary", state.NativeID, turn, kind)
	batch.events = append(batch.events, event)
	if kind != "started" && turn == state.TurnID {
		state.TurnID, state.Model, state.Effort = "", "", ""
	}
}

func parseCodexEfficiencyTokens(state *codexEfficiencyCursor, payload codexEfficiencyPayload, at time.Time, batch *codexEfficiencyBatch) {
	if !jsonValueReported(payload.Info) {
		// Codex also emits quota-only readings.
		return
	}
	var info codexEfficiencyInfo
	if json.Unmarshal(payload.Info, &info) != nil {
		batch.gap(state, stableSourceEventKey(string(payload.Info)))
		return
	}
	if !at.After(state.Usage.At) {
		return
	}
	state.Usage.At = at
	total, last := info.Total, info.Last
	if total != nil && info.ContextWindow > 0 && total.Total != nil && *total.Total == info.ContextWindow &&
		total.Input != nil && total.Output != nil && *total.Input == 0 && *total.Output == 0 {
		// Codex's synthetic context-full sample is followed by a new counter epoch.
		state.Usage.Baseline = nil
		state.Usage.BaselineVerified = false
		return
	}
	counters, _ := json.Marshal(info)
	key := stableSourceEventKey("codex-efficiency-tokens", state.NativeID, at.Format(time.RFC3339Nano), string(counters))
	selected, gap := selectCodexEfficiencyTokens(state, total, last)
	if gap {
		batch.gap(state, key)
	}
	if selected == nil || *selected.Input+*selected.Output == 0 {
		return
	}
	event := state.event("usage", at)
	event.Key = key
	event.Input, event.Cached, event.Output, event.Reasoning = selected.Input, selected.Cached, selected.Output, selected.Reasoning
	batch.events = append(batch.events, event)
}

func selectCodexEfficiencyTokens(state *codexEfficiencyCursor, total, last *codexEfficiencyCounters) (*codexEfficiencyCounters, bool) {
	watermark := &state.Usage
	if !total.valid() {
		if !last.valid() {
			return nil, true
		}
		base := watermark.Baseline
		if !watermark.BaselineVerified {
			// A last-only reading proves an increment but says nothing about
			// the cumulative origin. Keep that distinction across restarts.
			watermark.Baseline = last
			return last, base == nil || total != nil
		}
		// Bridge last-only readings into an established baseline so a later
		// cumulative snapshot does not count them again.
		watermark.Baseline = &codexEfficiencyCounters{
			Input: addCodexCounters(base.Input, last.Input), Cached: addCodexCounters(base.Cached, last.Cached),
			Output: addCodexCounters(base.Output, last.Output), Reasoning: addCodexCounters(base.Reasoning, last.Reasoning),
		}
		if !watermark.Baseline.valid() {
			watermark.Baseline = last
			watermark.BaselineVerified = false
			return last, true
		}
		return last, total != nil
	}
	base, verified := watermark.Baseline, watermark.BaselineVerified
	watermark.Baseline = total
	watermark.BaselineVerified = true
	if base == nil {
		if last.valid() && (*total.Input != *last.Input || *total.Output != *last.Output) {
			// A retained suffix can start with an already accumulated counter.
			return last, true
		}
		return total, last != nil && !last.valid()
	}
	if !verified {
		// Establish the origin without charging the historical difference.
		// A simultaneous last reading can repeat an increment already seen.
		return nil, true
	}
	delta := codexEfficiencyDelta(total, base)
	if *delta.Input == 0 && *delta.Output == 0 {
		// Last remains populated on repeated cumulative snapshots.
		return nil, false
	}
	if !delta.valid() {
		// A reset can start a fresh counter epoch on resume. Use the first
		// increment only when the snapshot establishes that it is the
		// entire new epoch. The watermark already excluded copied readings.
		if last.valid() && *total.Input == *last.Input && *total.Output == *last.Output {
			return last, true
		}
		return nil, true
	}
	if last.valid() && (*delta.Input != *last.Input || *delta.Output != *last.Output) {
		// There is a gap in per-event evidence. The last increment is safe to
		// assign to the current configuration when contained in the delta.
		if *last.Input <= *delta.Input && *last.Output <= *delta.Output {
			return last, true
		}
		return nil, true
	}
	if last.valid() {
		if delta.Cached == nil {
			delta.Cached = last.Cached
		}
		if delta.Reasoning == nil {
			delta.Reasoning = last.Reasoning
		}
	}
	return delta, last != nil && !last.valid()
}

func addCodexCounters(left, right *int64) *int64 {
	if left == nil || right == nil || *left > math.MaxInt64-*right {
		return nil
	}
	sum := *left + *right
	return &sum
}

func appendCodexQuotaSnapshots(payload codexEfficiencyPayload, at time.Time, batch *codexEfficiencyBatch) {
	var limits struct {
		LimitID   string                 `json:"limit_id"`
		Primary   *codexEfficiencyWindow `json:"primary"`
		Secondary *codexEfficiencyWindow `json:"secondary"`
	}
	if !jsonValueReported(payload.RateLimits) || json.Unmarshal(payload.RateLimits, &limits) != nil {
		return
	}
	for _, entry := range []struct {
		slot   string
		window *codexEfficiencyWindow
	}{{"primary", limits.Primary}, {"secondary", limits.Secondary}} {
		w := entry.window
		if w == nil || w.Percent == nil || *w.Percent < 0 {
			continue
		}
		limitID := codexEfficiencyIdentifier(limits.LimitID)
		encoded, _ := json.Marshal(w)
		batch.snapshots = append(batch.snapshots, domain.CodexQuotaSnapshot{
			Key: stableSourceEventKey("codex-efficiency-quota", at.Format(time.RFC3339Nano), limitID, entry.slot, string(encoded)),
			At:  at, LimitID: limitID, Slot: entry.slot, WindowMinutes: positiveCodexValue(w.Minutes),
			ResetsAt: positiveCodexValue(w.Reset), UsedPercent: *w.Percent,
		})
	}
}

func positiveCodexValue(value *int64) *int64 {
	if value == nil || *value <= 0 {
		return nil
	}
	return value
}

func codexEfficiencyIdentifier(value string) string {
	if len(value) > 128 {
		return ""
	}
	for _, c := range value {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == '/', c == ':':
		default:
			return ""
		}
	}
	return value
}
