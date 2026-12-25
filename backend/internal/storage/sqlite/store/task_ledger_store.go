//ao:lifecycle dormant

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// The task ledger binds stable task and attempt identity onto existing session,
// worktree and PR rows. It ships disabled: the daemon neither runs the backfill
// nor enables claims, and no existing write path consults the ledger.

// MaxTaskLedgerBatch bounds how many rows of each kind one backfill step writes.
const MaxTaskLedgerBatch = 500

// Reasons recorded on attempts the ledger creates by itself.
const (
	taskAttemptReasonBackfill = "backfill"
	taskAttemptReasonClaim    = "claim"
)

var (
	// ErrTaskClaimsDisabled means new claims are switched off (the default).
	ErrTaskClaimsDisabled = errors.New("task ledger claims are disabled")
	// ErrTaskClaimIneligible means the session cannot hold write authority.
	ErrTaskClaimIneligible = errors.New("session cannot hold a task claim")
	// ErrTaskClaimNotActive means the attempt holds no active claim.
	ErrTaskClaimNotActive = errors.New("task attempt holds no active claim")
)

// TaskClaimConflictError names the attempt that already holds a resource.
type TaskClaimConflictError struct {
	Kind   domain.TaskResourceKind
	Key    string
	Holder string
}

func (e TaskClaimConflictError) Error() string {
	return fmt.Sprintf("%s %s is already claimed by attempt %s", e.Kind, e.Key, e.Holder)
}

// TaskQuarantinedError means the session's identity is held for review.
type TaskQuarantinedError struct {
	SessionID domain.SessionID
	Reason    domain.TaskQuarantineReason
	Detail    string
}

func (e TaskQuarantinedError) Error() string {
	return fmt.Sprintf("session %s is quarantined in the task ledger: %s: %s", e.SessionID, e.Reason, e.Detail)
}

// SetTaskClaimsEnabled switches new claims on or off. Switching them off keeps
// every mapping and claim, and still allows releases.
func (s *Store) SetTaskClaimsEnabled(enabled bool) {
	s.taskClaimsEnabled.Store(enabled)
}

// BackfillTaskLedger binds at most limit sessions, worktrees and PRs to task
// attempts in one transaction. Progress is the bindings themselves, so a run
// interrupted at any point continues from the rows still unbound. It grants no
// write claim, and touches only ledger tables and the task_attempt_id columns.
func (s *Store) BackfillTaskLedger(ctx context.Context, limit int, now time.Time) (domain.TaskLedgerBatch, error) {
	if limit < 1 || limit > MaxTaskLedgerBatch {
		return domain.TaskLedgerBatch{}, fmt.Errorf("task ledger batch must be between 1 and %d", MaxTaskLedgerBatch)
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return domain.TaskLedgerBatch{}, err
	}
	defer s.writeMu.Unlock()
	var batch domain.TaskLedgerBatch
	err := s.inTx(ctx, "backfill task ledger", func(q *gen.Queries) error {
		batch = domain.TaskLedgerBatch{}
		pending, err := q.ListTaskLedgerPendingSessions(ctx, int64(limit))
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			resolver, err := newTaskIdentityResolver(ctx, q)
			if err != nil {
				return err
			}
			live, err := newLiveTaskSessions(ctx, q, resolver)
			if err != nil {
				return err
			}
			for _, row := range pending {
				session := gen.GetTaskLedgerSessionRow(row)
				origin, hold, err := resolver.origin(ctx, session)
				if err != nil {
					return err
				}
				if hold == nil {
					hold = live.conflict(session, origin)
				}
				if hold != nil {
					if err := q.UpsertTaskLedgerQuarantine(ctx, gen.UpsertTaskLedgerQuarantineParams{
						SessionID: string(session.ID), Reason: string(hold.Reason), Detail: hold.Detail, ObservedAt: now.UTC(),
					}); err != nil {
						return err
					}
					batch.SessionsQuarantined++
					continue
				}
				if _, err := bindTaskAttempt(ctx, q, session, origin, taskAttemptReasonBackfill, now); err != nil {
					return err
				}
				batch.SessionsBound++
			}
		}
		worktrees, err := q.BackfillWorktreeTaskAttempts(ctx, int64(limit))
		if err != nil {
			return err
		}
		prs, err := q.BackfillPRTaskAttempts(ctx, int64(limit))
		if err != nil {
			return err
		}
		batch.WorktreesBound, batch.PRsBound = int(worktrees), int(prs)
		batch.Done = len(pending) < limit && batch.WorktreesBound < limit && batch.PRsBound < limit
		return nil
	})
	if err != nil {
		return domain.TaskLedgerBatch{}, err
	}
	return batch, nil
}

// RequeueTaskLedgerQuarantine lets the next backfill judge held sessions again,
// after the conflicting rows changed. It binds nothing itself.
func (s *Store) RequeueTaskLedgerQuarantine(ctx context.Context) (int, error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return 0, err
	}
	defer s.writeMu.Unlock()
	rows, err := s.qw.ClearTaskLedgerQuarantine(ctx)
	if err != nil {
		return 0, fmt.Errorf("requeue task ledger quarantine: %w", err)
	}
	return int(rows), nil
}

// ListTaskLedgerQuarantine returns every held session.
func (s *Store) ListTaskLedgerQuarantine(ctx context.Context) ([]domain.TaskQuarantine, error) {
	rows, err := s.qr.ListTaskLedgerQuarantine(ctx)
	if err != nil {
		return nil, fmt.Errorf("list task ledger quarantine: %w", err)
	}
	out := make([]domain.TaskQuarantine, len(rows))
	for i, row := range rows {
		out[i] = domain.TaskQuarantine{
			SessionID: domain.SessionID(row.SessionID), Reason: domain.TaskQuarantineReason(row.Reason),
			Detail: row.Detail, ObservedAt: row.ObservedAt,
		}
	}
	return out, nil
}

// GetSessionTaskAttempt returns the attempt a session is currently bound to.
func (s *Store) GetSessionTaskAttempt(ctx context.Context, id domain.SessionID) (domain.TaskAttempt, bool, error) {
	session, err := s.qr.GetTaskLedgerSession(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TaskAttempt{}, false, nil
	}
	if err != nil {
		return domain.TaskAttempt{}, false, fmt.Errorf("get task attempt for %s: %w", id, err)
	}
	if !session.TaskAttemptID.Valid {
		return domain.TaskAttempt{}, false, nil
	}
	attempt, err := s.qr.GetTaskLedgerAttempt(ctx, session.TaskAttemptID.String)
	if err != nil {
		return domain.TaskAttempt{}, false, fmt.Errorf("get task attempt %s: %w", session.TaskAttemptID.String, err)
	}
	return taskAttemptFromGen(attempt), true, nil
}

// ClaimTaskAttempt gives a live session exclusive write authority over its
// task, recorded workspaces and PRs, or none of them. Repeating the call for
// the holder keeps the attempt and adds resources recorded since. A session
// whose attempt was released, or superseded, gets a successor attempt.
//
// The backfill must be complete first: only it detects live sessions that
// already overlap without holding a claim.
func (s *Store) ClaimTaskAttempt(ctx context.Context, req domain.TaskClaimRequest, now time.Time) (domain.TaskAttempt, error) {
	if !s.taskClaimsEnabled.Load() {
		return domain.TaskAttempt{}, ErrTaskClaimsDisabled
	}
	if strings.TrimSpace(req.Reason) == "" || strings.TrimSpace(req.Evidence) == "" {
		return domain.TaskAttempt{}, errors.New("task claim needs a reason and evidence")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return domain.TaskAttempt{}, err
	}
	defer s.writeMu.Unlock()
	var claimed gen.TaskLedgerAttempt
	err := s.inTx(ctx, "claim task attempt", func(q *gen.Queries) error {
		session, err := q.GetTaskLedgerSession(ctx, req.SessionID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s does not exist", ErrTaskClaimIneligible, req.SessionID)
		}
		if err != nil {
			return err
		}
		if session.IsTerminated || session.IsTaskPreparation {
			return fmt.Errorf("%w: %s is terminated or still a preparation", ErrTaskClaimIneligible, req.SessionID)
		}
		claimed, err = attemptForClaim(ctx, q, session, req, now)
		if err != nil {
			return err
		}
		return claimTaskResources(ctx, q, session, claimed, now)
	})
	if err != nil {
		return domain.TaskAttempt{}, err
	}
	return taskAttemptFromGen(claimed), nil
}

// ReleaseTaskAttempt ends an attempt's claims. The caller supplies the evidence
// that its writer can no longer write; elapsed time alone is not evidence. It
// works while claims are disabled so a revert can drain them.
func (s *Store) ReleaseTaskAttempt(ctx context.Context, attemptID, evidence string, now time.Time) error {
	if strings.TrimSpace(evidence) == "" {
		return errors.New("releasing a task attempt needs evidence")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	rows, err := s.qw.ReleaseTaskLedgerClaims(ctx, gen.ReleaseTaskLedgerClaimsParams{
		ReleasedAt: sql.NullTime{Time: now.UTC(), Valid: true}, ReleaseEvidence: evidence, AttemptID: attemptID,
	})
	if err != nil {
		return fmt.Errorf("release task attempt %s: %w", attemptID, err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrTaskClaimNotActive, attemptID)
	}
	return nil
}

// attemptForClaim returns the attempt the session should hold, creating the
// binding or a successor when needed.
func attemptForClaim(ctx context.Context, q *gen.Queries, session gen.GetTaskLedgerSessionRow, req domain.TaskClaimRequest, now time.Time) (gen.TaskLedgerAttempt, error) {
	if !session.TaskAttemptID.Valid {
		held, err := q.GetTaskLedgerQuarantine(ctx, string(session.ID))
		if err == nil {
			return gen.TaskLedgerAttempt{}, TaskQuarantinedError{
				SessionID: session.ID, Reason: domain.TaskQuarantineReason(held.Reason), Detail: held.Detail,
			}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return gen.TaskLedgerAttempt{}, err
		}
	}
	resolver, err := newTaskIdentityResolver(ctx, q)
	if err != nil {
		return gen.TaskLedgerAttempt{}, err
	}
	origin, hold, err := resolver.origin(ctx, session)
	if err != nil {
		return gen.TaskLedgerAttempt{}, err
	}
	if hold != nil {
		return gen.TaskLedgerAttempt{}, *hold
	}
	if !session.TaskAttemptID.Valid {
		// Overlapping live sessions are not held here: the claim itself decides
		// which one of them writes.
		return bindTaskAttempt(ctx, q, session, origin, taskAttemptReasonClaim, now)
	}

	current, err := q.GetTaskLedgerAttempt(ctx, session.TaskAttemptID.String)
	if err != nil {
		return gen.TaskLedgerAttempt{}, err
	}
	if origin.existing == nil || origin.existing.ID != current.TaskID {
		return gen.TaskLedgerAttempt{}, fmt.Errorf("%w: %s no longer matches the task it is bound to", ErrTaskClaimIneligible, session.ID)
	}
	holder, err := q.GetActiveTaskLedgerClaim(ctx, gen.GetActiveTaskLedgerClaimParams{
		ResourceKind: string(domain.TaskResourceTask), ResourceKey: current.TaskID,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return gen.TaskLedgerAttempt{}, err
	}
	if err == nil {
		if holder.AttemptID != current.ID {
			return gen.TaskLedgerAttempt{}, TaskClaimConflictError{
				Kind: domain.TaskResourceTask, Key: current.TaskID, Holder: holder.AttemptID,
			}
		}
		return current, nil
	}
	latest, err := q.GetLatestTaskLedgerAttempt(ctx, current.TaskID)
	if err != nil {
		return gen.TaskLedgerAttempt{}, err
	}
	used, err := q.CountTaskLedgerAttemptClaims(ctx, current.ID)
	if err != nil {
		return gen.TaskLedgerAttempt{}, err
	}
	if used == 0 && latest.ID == current.ID {
		return current, nil
	}
	successor := gen.TaskLedgerAttempt{
		ID: uuid.NewString(), TaskID: current.TaskID, Ordinal: latest.Ordinal + 1,
		PredecessorAttemptID: sql.NullString{String: latest.ID, Valid: true},
		SessionID:            string(session.ID), Reason: req.Reason, Evidence: req.Evidence, CreatedAt: now.UTC(),
	}
	return successor, insertTaskAttempt(ctx, q, session.ID, successor)
}

func claimTaskResources(ctx context.Context, q *gen.Queries, session gen.GetTaskLedgerSessionRow, attempt gen.TaskLedgerAttempt, now time.Time) error {
	ref := sql.NullString{String: attempt.ID, Valid: true}
	if err := q.SetSessionWorktreesTaskAttempt(ctx, gen.SetSessionWorktreesTaskAttemptParams{AttemptID: ref, SessionID: session.ID}); err != nil {
		return err
	}
	if err := q.SetSessionPRsTaskAttempt(ctx, gen.SetSessionPRsTaskAttemptParams{AttemptID: ref, SessionID: session.ID}); err != nil {
		return err
	}
	worktrees, err := q.ListSessionWorktrees(ctx, session.ID)
	if err != nil {
		return err
	}
	paths := map[string]bool{}
	addWorkspacePath(paths, session.WorkspacePath)
	for _, worktree := range worktrees {
		addWorkspacePath(paths, worktree.WorktreePath)
	}
	if err := claimTaskResource(ctx, q, attempt.ID, domain.TaskResourceTask, attempt.TaskID, now); err != nil {
		return err
	}
	for _, path := range sortedKeys(paths) {
		if err := claimTaskResource(ctx, q, attempt.ID, domain.TaskResourceWorkspace, path, now); err != nil {
			return err
		}
	}
	urls, err := q.ListSessionPRURLs(ctx, session.ID)
	if err != nil {
		return err
	}
	for _, url := range urls {
		if err := claimTaskResource(ctx, q, attempt.ID, domain.TaskResourcePR, url, now); err != nil {
			return err
		}
	}
	return nil
}

// claimTaskResource reports who holds a taken resource. The partial unique
// index stays the constraint that decides.
func claimTaskResource(ctx context.Context, q *gen.Queries, attemptID string, kind domain.TaskResourceKind, key string, now time.Time) error {
	holder, err := q.GetActiveTaskLedgerClaim(ctx, gen.GetActiveTaskLedgerClaimParams{ResourceKind: string(kind), ResourceKey: key})
	if err == nil {
		if holder.AttemptID == attemptID {
			return nil
		}
		return TaskClaimConflictError{Kind: kind, Key: key, Holder: holder.AttemptID}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return q.InsertTaskLedgerClaim(ctx, gen.InsertTaskLedgerClaimParams{
		AttemptID: attemptID, ResourceKind: string(kind), ResourceKey: key, ClaimedAt: now.UTC(),
	})
}

// taskOrigin is the durable identity a session belongs to. existing is set when
// the ledger already has the task, possibly under an earlier repository name.
type taskOrigin struct {
	projectID string
	kind      domain.TaskOriginKind
	key       string
	existing  *gen.TaskLedgerTask
}

// bindTaskAttempt records a new attempt for the session, and its task if new.
func bindTaskAttempt(ctx context.Context, q *gen.Queries, session gen.GetTaskLedgerSessionRow, origin taskOrigin, reason string, now time.Time) (gen.TaskLedgerAttempt, error) {
	attempt := gen.TaskLedgerAttempt{
		ID: uuid.NewString(), Ordinal: 1, SessionID: string(session.ID), Reason: reason,
		Evidence: "origin:" + string(origin.kind), CreatedAt: now.UTC(),
	}
	if origin.existing == nil {
		attempt.TaskID = uuid.NewString()
		if err := q.InsertTaskLedgerTask(ctx, gen.InsertTaskLedgerTaskParams{
			ID: attempt.TaskID, ProjectID: origin.projectID, OriginKind: string(origin.kind), OriginKey: origin.key, CreatedAt: now.UTC(),
		}); err != nil {
			return gen.TaskLedgerAttempt{}, err
		}
	} else {
		attempt.TaskID = origin.existing.ID
		latest, err := q.GetLatestTaskLedgerAttempt(ctx, attempt.TaskID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return gen.TaskLedgerAttempt{}, err
		}
		if err == nil {
			attempt.Ordinal = latest.Ordinal + 1
			ended, err := endedBefore(ctx, q, latest, session.CreatedAt)
			if err != nil {
				return gen.TaskLedgerAttempt{}, err
			}
			if ended {
				attempt.PredecessorAttemptID = sql.NullString{String: latest.ID, Valid: true}
			}
		}
	}
	return attempt, insertTaskAttempt(ctx, q, session.ID, attempt)
}

func insertTaskAttempt(ctx context.Context, q *gen.Queries, id domain.SessionID, attempt gen.TaskLedgerAttempt) error {
	if err := q.InsertTaskLedgerAttempt(ctx, gen.InsertTaskLedgerAttemptParams(attempt)); err != nil {
		return err
	}
	return q.SetSessionTaskAttempt(ctx, gen.SetSessionTaskAttemptParams{
		TaskAttemptID: sql.NullString{String: attempt.ID, Valid: true}, ID: id,
	})
}

// endedBefore reports whether the attempt's session is recorded as terminated
// before start. Anything unrecorded is unknown, so no lineage is asserted.
func endedBefore(ctx context.Context, q *gen.Queries, attempt gen.TaskLedgerAttempt, start time.Time) (bool, error) {
	end, err := q.GetTaskLedgerSessionEnd(ctx, gen.GetTaskLedgerSessionEndParams{
		ID: domain.SessionID(attempt.SessionID), TaskAttemptID: sql.NullString{String: attempt.ID, Valid: true},
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// terminated_at has whole-second precision, rounded down.
	return end.IsTerminated && end.TerminatedAt.Valid && !start.Before(end.TerminatedAt.Time.Add(time.Second)), nil
}

// taskIdentityResolver derives task identity from durable session facts.
type taskIdentityResolver struct {
	q       *gen.Queries
	renames []domain.RepositoryRename
	next    map[string]string // host/old name -> name
}

func newTaskIdentityResolver(ctx context.Context, q *gen.Queries) (*taskIdentityResolver, error) {
	rows, err := q.ListRepositoryRenames(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repository renames: %w", err)
	}
	r := &taskIdentityResolver{q: q, next: make(map[string]string, len(rows))}
	for _, row := range rows {
		rename := domain.RepositoryRename{
			Host: strings.ToLower(row.Host), OldName: strings.ToLower(row.OldName), Name: strings.ToLower(row.Name),
		}
		r.renames = append(r.renames, rename)
		r.next[rename.Host+"/"+rename.OldName] = rename.Name
	}
	return r, nil
}

// currentRepo follows recorded renames, and fails on a cycle.
func (r *taskIdentityResolver) currentRepo(host, repo string) (string, bool) {
	for range len(r.next) + 1 {
		name, ok := r.next[host+"/"+repo]
		if !ok {
			return repo, true
		}
		repo = name
	}
	return "", false
}

// issueKey is the issue's key under its repository's current name.
func (r *taskIdentityResolver) issueKey(id domain.IssueID) (domain.TaskIssueRef, *TaskQuarantinedError) {
	ref, ok := domain.ParseTaskIssueRef(id)
	if !ok {
		return ref, &TaskQuarantinedError{Reason: domain.TaskQuarantineUnrecognizedIssue, Detail: strconv.Quote(string(id))}
	}
	repo, ok := r.currentRepo(ref.Host, ref.Repo)
	if !ok {
		return ref, &TaskQuarantinedError{Reason: domain.TaskQuarantineRepositoryAlias, Detail: "rename cycle at " + ref.Host + "/" + ref.Repo}
	}
	return ref.WithRepo(repo), nil
}

// origin returns the session's task identity, or why it must be held.
func (r *taskIdentityResolver) origin(ctx context.Context, session gen.GetTaskLedgerSessionRow) (taskOrigin, *TaskQuarantinedError, error) {
	origin := taskOrigin{projectID: projectIDString(session.ProjectID)}
	hold := func(reason domain.TaskQuarantineReason, detail string) (taskOrigin, *TaskQuarantinedError, error) {
		return taskOrigin{}, &TaskQuarantinedError{SessionID: session.ID, Reason: reason, Detail: detail}, nil
	}
	switch {
	case session.IssueID != "" && session.AutomationRunID != nil:
		return hold(domain.TaskQuarantineAmbiguousOrigin, fmt.Sprintf("issue %q and automation run %s", session.IssueID, *session.AutomationRunID))
	case session.IssueID != "":
		return r.issueOrigin(ctx, session, origin)
	case session.AutomationRunID != nil:
		owner, err := r.q.GetAutomationRunSession(ctx, *session.AutomationRunID)
		if err != nil {
			return taskOrigin{}, nil, fmt.Errorf("get automation run %s: %w", *session.AutomationRunID, err)
		}
		if owner != nil && *owner != session.ID {
			return hold(domain.TaskQuarantineAutomationRun, fmt.Sprintf("run %s belongs to session %s", *session.AutomationRunID, *owner))
		}
		origin.kind, origin.key = domain.TaskOriginAutomationRun, string(*session.AutomationRunID)
	case session.ClientRequestID != "":
		origin.kind, origin.key = domain.TaskOriginClientRequest, session.ClientRequestID
	default:
		// The creation time tells apart two sessions that got the same id, which
		// happens when a failed launch rolls its seed row back.
		origin.kind = domain.TaskOriginSession
		origin.key = fmt.Sprintf("%s@%d", session.ID, session.CreatedAt.UnixNano())
	}
	task, err := r.task(ctx, origin.projectID, origin.kind, origin.key)
	origin.existing = task
	return origin, nil, err
}

func (r *taskIdentityResolver) issueOrigin(ctx context.Context, session gen.GetTaskLedgerSessionRow, origin taskOrigin) (taskOrigin, *TaskQuarantinedError, error) {
	ref, hold := r.issueKey(session.IssueID)
	if hold != nil {
		hold.SessionID = session.ID
		return taskOrigin{}, hold, nil
	}
	origin.kind, origin.key = domain.TaskOriginIssue, ref.Key()
	// A task first seen before the rename was recorded keeps its old key.
	keys := map[string]bool{ref.Key(): true}
	for _, rename := range r.renames {
		if rename.Host != ref.Host {
			continue
		}
		if repo, ok := r.currentRepo(rename.Host, rename.OldName); ok && repo == ref.Repo {
			keys[ref.WithRepo(rename.OldName).Key()] = true
		}
	}
	for _, key := range sortedKeys(keys) {
		task, err := r.task(ctx, origin.projectID, origin.kind, key)
		if err != nil {
			return taskOrigin{}, nil, err
		}
		if task == nil {
			continue
		}
		if origin.existing != nil {
			return taskOrigin{}, &TaskQuarantinedError{
				SessionID: session.ID, Reason: domain.TaskQuarantineRepositoryAlias,
				Detail: fmt.Sprintf("tasks exist under both %s and %s", origin.existing.OriginKey, task.OriginKey),
			}, nil
		}
		origin.existing = task
	}
	return origin, nil, nil
}

func (r *taskIdentityResolver) task(ctx context.Context, projectID string, kind domain.TaskOriginKind, key string) (*gen.TaskLedgerTask, error) {
	task, err := r.q.GetTaskLedgerTask(ctx, gen.GetTaskLedgerTaskParams{ProjectID: projectID, OriginKind: string(kind), OriginKey: key})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task %s: %w", key, err)
	}
	return &task, nil
}

// liveTaskSessions indexes live sessions by issue and workspace, so an overlap
// between two possible writers is held rather than resolved by row order.
type liveTaskSessions struct {
	byIssue     map[string]map[string]bool
	byWorkspace map[string]map[string]bool
	workspaces  map[domain.SessionID]map[string]bool
}

func newLiveTaskSessions(ctx context.Context, q *gen.Queries, resolver *taskIdentityResolver) (*liveTaskSessions, error) {
	sessions, err := q.ListTaskLedgerLiveSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list live sessions: %w", err)
	}
	worktrees, err := q.ListTaskLedgerLiveWorktrees(ctx)
	if err != nil {
		return nil, fmt.Errorf("list live worktrees: %w", err)
	}
	live := &liveTaskSessions{
		byIssue: map[string]map[string]bool{}, byWorkspace: map[string]map[string]bool{},
		workspaces: map[domain.SessionID]map[string]bool{},
	}
	for _, session := range sessions {
		live.addWorkspace(session.ID, session.WorkspacePath)
		if session.IssueID == "" {
			continue
		}
		if ref, hold := resolver.issueKey(session.IssueID); hold == nil {
			addMember(live.byIssue, projectIDString(session.ProjectID)+"\x00"+ref.Key(), string(session.ID))
		}
	}
	for _, worktree := range worktrees {
		live.addWorkspace(worktree.SessionID, worktree.WorktreePath)
	}
	return live, nil
}

func (l *liveTaskSessions) addWorkspace(id domain.SessionID, path string) {
	if l.workspaces[id] == nil {
		l.workspaces[id] = map[string]bool{}
	}
	addWorkspacePath(l.workspaces[id], path)
	for path := range l.workspaces[id] {
		addMember(l.byWorkspace, path, string(id))
	}
}

func (l *liveTaskSessions) conflict(session gen.GetTaskLedgerSessionRow, origin taskOrigin) *TaskQuarantinedError {
	if session.IsTerminated {
		return nil
	}
	if origin.kind == domain.TaskOriginIssue {
		if ids := l.byIssue[origin.projectID+"\x00"+origin.key]; len(ids) > 1 {
			return &TaskQuarantinedError{
				SessionID: session.ID, Reason: domain.TaskQuarantineActiveIssue,
				Detail: origin.key + " is live in " + strings.Join(sortedKeys(ids), ", "),
			}
		}
	}
	for _, path := range sortedKeys(l.workspaces[session.ID]) {
		if ids := l.byWorkspace[path]; len(ids) > 1 {
			return &TaskQuarantinedError{
				SessionID: session.ID, Reason: domain.TaskQuarantineActiveWorkspace,
				Detail: "workspace is shared by " + strings.Join(sortedKeys(ids), ", "),
			}
		}
	}
	return nil
}

// TaskLedgerParity compares the ledger with the authoritative rows in one read
// snapshot. It changes nothing.
func (s *Store) TaskLedgerParity(ctx context.Context) (domain.TaskLedgerParity, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.TaskLedgerParity{}, fmt.Errorf("begin task ledger parity: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	report, err := taskLedgerParity(ctx, s.qr.WithTx(tx))
	if err != nil {
		return domain.TaskLedgerParity{}, fmt.Errorf("task ledger parity: %w", err)
	}
	return report, nil
}

func taskLedgerParity(ctx context.Context, q *gen.Queries) (domain.TaskLedgerParity, error) {
	report := domain.TaskLedgerParity{Quarantined: map[domain.TaskQuarantineReason]int{}}
	quarantined, err := q.ListTaskLedgerQuarantine(ctx)
	if err != nil {
		return report, err
	}
	for _, row := range quarantined {
		report.Quarantined[domain.TaskQuarantineReason(row.Reason)]++
	}
	sessions, err := q.CountTaskLedgerSessions(ctx)
	if err != nil {
		return report, err
	}
	report.Sessions = domain.TaskLedgerReferences{
		Total: int(sessions.Eligible), Bound: int(sessions.Bound),
		Pending: int(sessions.Eligible-sessions.Bound) - len(quarantined),
	}
	worktrees, err := q.CountTaskLedgerWorktrees(ctx)
	if err != nil {
		return report, err
	}
	report.Worktrees = domain.TaskLedgerReferences{
		Total: int(worktrees.Total), Bound: int(worktrees.Bound), Pending: int(worktrees.Pending), Mismatched: int(worktrees.Mismatched),
	}
	prs, err := q.CountTaskLedgerPRs(ctx)
	if err != nil {
		return report, err
	}
	report.PRs = domain.TaskLedgerReferences{
		Total: int(prs.Total), Bound: int(prs.Bound), Pending: int(prs.Pending), Mismatched: int(prs.Mismatched),
	}
	for _, count := range []struct {
		into *int
		read func(context.Context) (int64, error)
	}{
		{&report.Sessions.Mismatched, q.CountTaskLedgerSessionMismatches},
		{&report.Preparations, q.CountTaskLedgerPreparations},
		{&report.Tasks, q.CountTaskLedgerTasks},
		{&report.Attempts, q.CountTaskLedgerAttempts},
		{&report.ActiveClaims, q.CountTaskLedgerActiveClaims},
		{&report.StaleClaims, q.CountTaskLedgerStaleClaims},
	} {
		value, err := count.read(ctx)
		if err != nil {
			return report, err
		}
		*count.into = int(value)
	}
	report.IdentityMismatches, err = taskIdentityMismatches(ctx, q)
	return report, err
}

// taskIdentityMismatches derives each bound session's issue identity again. A
// session's project or issue can change after it was bound.
func taskIdentityMismatches(ctx context.Context, q *gen.Queries) ([]domain.SessionID, error) {
	resolver, err := newTaskIdentityResolver(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListTaskLedgerBoundSessions(ctx)
	if err != nil {
		return nil, err
	}
	var out []domain.SessionID
	for _, row := range rows {
		same := projectIDString(row.ProjectID) == row.TaskProjectID &&
			(row.IssueID != "") == (row.OriginKind == string(domain.TaskOriginIssue))
		if same && row.IssueID != "" {
			ref, hold := resolver.issueKey(row.IssueID)
			same = hold == nil && resolver.sameIssue(ref, row.OriginKey)
		}
		if !same {
			out = append(out, row.ID)
		}
	}
	return out, nil
}

// sameIssue reports whether a stored origin key names ref under any of its
// repository's recorded names.
func (r *taskIdentityResolver) sameIssue(ref domain.TaskIssueRef, key string) bool {
	if ref.Key() == key {
		return true
	}
	for _, rename := range r.renames {
		if rename.Host != ref.Host || ref.WithRepo(rename.OldName).Key() != key {
			continue
		}
		repo, ok := r.currentRepo(rename.Host, rename.OldName)
		return ok && repo == ref.Repo
	}
	return false
}

func taskAttemptFromGen(row gen.TaskLedgerAttempt) domain.TaskAttempt {
	return domain.TaskAttempt{
		ID: row.ID, TaskID: row.TaskID, Ordinal: int(row.Ordinal), PredecessorID: row.PredecessorAttemptID.String,
		SessionID: domain.SessionID(row.SessionID), Reason: row.Reason, Evidence: row.Evidence, CreatedAt: row.CreatedAt,
	}
}

func projectIDString(id *domain.ProjectID) string {
	if id == nil {
		return ""
	}
	return string(*id)
}

// addWorkspacePath records the path as stored, cleaned. It never reads the
// filesystem, so it cannot disturb a checkout.
func addWorkspacePath(paths map[string]bool, path string) {
	if path != "" {
		paths[filepath.Clean(path)] = true
	}
}

func addMember(index map[string]map[string]bool, key, member string) {
	if index[key] == nil {
		index[key] = map[string]bool{}
	}
	index[key][member] = true
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
