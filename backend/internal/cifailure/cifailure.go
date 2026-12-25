// Package cifailure is the deterministic policy that separates CI
// infrastructure failures from code failures before a worker is woken.
//
// It has two pure halves. Classify reads job/step/annotation evidence and
// returns a Class with a reason. Reserve spends a bounded, persisted retry
// budget per (PR, head, check). Neither performs I/O, and neither uses a model.
package cifailure

import (
	"strings"
	"time"
)

// Class is the verdict on one failed check.
type Class string

const (
	// ClassCode is an actionable code/test failure: a user step ran and failed.
	ClassCode Class = "code"
	// ClassInfra is a probable infrastructure failure: the evidence says the
	// runner, not the repository's code, ended the job.
	ClassInfra Class = "infra"
	// ClassSuperseded means a newer run replaced this one; nothing to do.
	ClassSuperseded Class = "superseded"
	// ClassUnknown is any failure the evidence cannot place. It never passes.
	ClassUnknown Class = "unknown"
)

// Step is one executed (or skipped) job step.
type Step struct {
	Name       string
	Status     string // queued, in_progress, completed
	Conclusion string // success, failure, cancelled, skipped, timed_out, ""
	Started    bool
}

// Evidence is everything the classifier may look at for one failed check.
type Evidence struct {
	// Fetched is false when the provider could not return job evidence.
	Fetched bool
	// Denied is true when the fetch failed for lack of permission.
	Denied bool
	// FetchError is a short provider error when Fetched is false.
	FetchError string

	JobStatus     string // completed, in_progress, queued
	JobConclusion string // failure, cancelled, timed_out, ...
	Steps         []Step
	// Annotations are the job's check-run annotation messages.
	Annotations []string
}

// Verdict is the classification and the human-readable reason behind it.
type Verdict struct {
	Class  Class
	Reason string
}

var supersededPhrases = []string{
	"canceling since a higher priority waiting request",
	"canceling since a higher priority pending request",
	"cancelled by a newer run",
}

var infraPhrases = []string{
	"runner has received a shutdown signal",
	"lost communication with the server",
	"hosted runner encountered an error",
	"the runner has been terminated",
	"runner provisioning failed",
	"no runner matching the specified labels",
	"the job was not acquired by runner",
	"received request to deprovision",
}

// bookkeeping steps run on every job and say nothing about the repository.
func isBookkeeping(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case n == "set up job", n == "complete job", n == "initialize containers",
		n == "stop containers", n == "set up runner":
		return true
	case strings.HasPrefix(n, "post "):
		return true
	}
	return false
}

func executed(s Step) bool {
	switch s.Conclusion {
	case "success", "failure", "timed_out":
		return true
	case "cancelled":
		return s.Started
	}
	return s.Status == "in_progress"
}

func matchAnnotation(annotations, phrases []string) (string, bool) {
	for _, a := range annotations {
		low := strings.ToLower(a)
		for _, p := range phrases {
			if strings.Contains(low, p) {
				return a, true
			}
		}
	}
	return "", false
}

// Classify returns the verdict for one failed or cancelled check. Cancellation
// or a timeout alone never proves infrastructure: the verdict needs steps and
// annotations that say what ran.
func Classify(ev Evidence) Verdict {
	if !ev.Fetched {
		reason := "job evidence unavailable"
		if ev.Denied {
			reason = "job evidence unavailable: permission denied"
		}
		if ev.FetchError != "" {
			reason += " (" + ev.FetchError + ")"
		}
		return Verdict{ClassUnknown, reason}
	}
	if a, ok := matchAnnotation(ev.Annotations, supersededPhrases); ok {
		return Verdict{ClassSuperseded, "superseded by a newer run: " + a}
	}
	if ev.JobStatus != "" && ev.JobStatus != "completed" {
		return Verdict{ClassUnknown, "job is " + ev.JobStatus + ", not completed"}
	}
	var userRan, userFailed, userTimedOut, setupFailed bool
	var failedStep string
	for _, s := range ev.Steps {
		if isBookkeeping(s.Name) {
			if s.Conclusion == "failure" {
				setupFailed = true
				failedStep = s.Name
			}
			continue
		}
		if !executed(s) {
			continue
		}
		userRan = true
		switch s.Conclusion {
		case "failure":
			userFailed, failedStep = true, s.Name
		case "timed_out":
			userTimedOut, failedStep = true, s.Name
		}
	}
	if a, ok := matchAnnotation(ev.Annotations, infraPhrases); ok && !userFailed {
		return Verdict{ClassInfra, "runner error: " + a}
	}
	if userFailed {
		return Verdict{ClassCode, "step failed: " + failedStep}
	}
	if userTimedOut || (ev.JobConclusion == "timed_out" && userRan) {
		return Verdict{ClassCode, "timed out during step execution"}
	}
	switch ev.JobConclusion {
	case "cancelled", "timed_out", "failure":
		if !userRan {
			if setupFailed {
				return Verdict{ClassUnknown, "setup step failed without a runner error: " + failedStep}
			}
			if len(ev.Steps) == 0 && ev.JobConclusion == "failure" {
				return Verdict{ClassUnknown, "job failed with no step evidence"}
			}
			// A cancellation or timeout before any step can be a manual or
			// policy cancel; without a runner error or supersession marker the
			// cause is unproven, so it stays unknown (a human decides).
			return Verdict{ClassUnknown, "job " + ev.JobConclusion + " before any step executed, but no runner error or supersession evidence"}
		}
		if ev.JobConclusion == "cancelled" {
			return Verdict{ClassUnknown, "job cancelled after steps ran; cancellation source unknown"}
		}
	}
	return Verdict{ClassUnknown, "evidence does not identify a cause"}
}

// Policy bounds the retry spend.
type Policy struct {
	MaxAttempts int
	BaseBackoff time.Duration
	// StaleAfter is how long a requested rerun may leave the same job
	// failing before the incident is escalated to a human.
	StaleAfter time.Duration
}

// DefaultPolicy is two reruns, 2m then 4m apart.
var DefaultPolicy = Policy{MaxAttempts: 2, BaseBackoff: 2 * time.Minute, StaleAfter: 30 * time.Minute}

// State is the durable incident state for one (PR, head, check).
type State string

// Incident states.
const (
	StateRetrying State = "retrying" // a rerun was requested or is backing off
	StateBlocked  State = "blocked"  // needs a human
	// StateActionable and StateSuperseded cache a classification; they are not
	// blocks and are not shown as such.
	StateActionable State = "actionable"
	StateSuperseded State = "superseded"
)

// Incident is the persisted retry ledger row.
type Incident struct {
	PRURL       string
	HeadSHA     string
	CheckName   string
	State       State
	Class       Class
	Reason      string
	JobID       string // job last classified
	RerunJobID  string // job the last rerun was requested for
	Attempts    int
	LastAttempt time.Time
	NextRetryAt time.Time
	RunURL      string
	UpdatedAt   time.Time
}

// Action is what the observer must do next.
type Action string

// Actions Reserve can return.
const (
	ActionRerun Action = "rerun" // attempt already reserved in the returned Incident
	ActionWait  Action = "wait"  // retry pending/backing off; do not wake the worker
	ActionBlock Action = "block" // needs a human; do not wake the worker
)

// Reserve decides the next action for a probable-infra failure and returns the
// updated incident to persist. rerunSupported is false when the provider
// cannot (or is not authorized to) rerun. It is idempotent: a rerun already
// requested for jobID is never requested again, and attempts only grow when a
// rerun is actually granted.
func Reserve(p Policy, prev *Incident, key Incident, jobID, reason string, rerunSupported bool, now time.Time) (Action, Incident) {
	inc := key
	if prev != nil {
		inc = *prev
	}
	inc.Class, inc.JobID, inc.UpdatedAt = ClassInfra, jobID, now
	if key.RunURL != "" {
		inc.RunURL = key.RunURL
	}
	describe := func(prefix string) string {
		return prefix + " (retries " + itoa(inc.Attempts) + "/" + itoa(p.MaxAttempts) + "): " + reason
	}
	switch {
	case inc.RerunJobID == jobID && jobID != "" && inc.State == StateBlocked:
		// A known denial (or earlier escalation) for this job stays blocked.
		return ActionBlock, inc
	case inc.RerunJobID == jobID && jobID != "":
		if now.Sub(inc.LastAttempt) >= p.StaleAfter {
			inc.State = StateBlocked
			inc.Reason = describe("rerun requested but the job did not restart")
			return ActionBlock, inc
		}
		inc.State = StateRetrying
		inc.Reason = describe("rerun requested, waiting for fresh CI")
		return ActionWait, inc
	case !rerunSupported:
		inc.State = StateBlocked
		inc.Reason = describe("probable infrastructure failure; rerun unavailable")
		return ActionBlock, inc
	case inc.Attempts >= p.MaxAttempts:
		inc.State = StateBlocked
		inc.Reason = describe("probable infrastructure failure; retry budget exhausted")
		return ActionBlock, inc
	case now.Before(inc.NextRetryAt):
		inc.State = StateRetrying
		inc.Reason = describe("backing off before next rerun")
		return ActionWait, inc
	}
	inc.Attempts++
	inc.RerunJobID = jobID
	inc.LastAttempt = now
	inc.NextRetryAt = now.Add(p.BaseBackoff << (inc.Attempts - 1))
	inc.State = StateRetrying
	inc.Reason = describe("probable infrastructure failure; rerun requested")
	return ActionRerun, inc
}

// Blocked builds a needs-human incident for a failure whose evidence cannot be
// read or classified. It does not spend retry budget.
func Blocked(prev *Incident, key Incident, class Class, jobID, reason string, now time.Time) Incident {
	inc := key
	if prev != nil {
		inc = *prev
	}
	inc.State, inc.Class, inc.JobID, inc.Reason, inc.UpdatedAt = StateBlocked, class, jobID, reason, now
	if key.RunURL != "" {
		inc.RunURL = key.RunURL
	}
	return inc
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
