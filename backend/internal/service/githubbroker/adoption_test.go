package githubbroker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func goodFacts() AdoptionFacts {
	return AdoptionFacts{
		Found: true, Authority: true, Active: true, ProjectActive: true, ProjectID: "project-1",
		Repos:    []string{"org/repo"},
		Branches: map[string]RepositoryBranch{"org/repo": {Head: "ao/session-1", Base: "main"}},
	}
}

// replaceBroker simulates a daemon replacement over the same grants file.
func replaceBroker(t *testing.T, path string, facts func() (AdoptionFacts, error)) *Broker {
	t.Helper()
	b, err := New(Config{Provider: &prTestProvider{actor: "w[bot]"}, AllowedRepos: []string{"org/repo", "org/other"}, GrantsPath: path})
	if err != nil {
		t.Fatalf("replacement New: %v", err)
	}
	b.SetAdoptionResolver(func(context.Context, domain.SessionID) (AdoptionFacts, error) { return facts() })
	return b
}

func registerOld(t *testing.T, path string, repos []string, branches map[string]RepositoryBranch) string {
	t.Helper()
	b, err := New(Config{Provider: &prTestProvider{actor: "w[bot]"}, AllowedRepos: []string{"org/repo", "org/other"}, GrantsPath: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	token, err := b.RegisterSessionWithBranches("session-1", "project-1", repos, branches)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return token
}

func issue(b *Broker, token string) error {
	_, err := b.IssueToken(context.Background(), IssueRequest{SessionID: "session-1", BrokerToken: token, Repository: "org/repo"})
	return err
}

func TestAdoptGrantsKeepsScopeWithoutRotatingCapability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants.json")
	token := registerOld(t, path, []string{"org/repo", "org/other"}, map[string]RepositoryBranch{"org/repo": {Head: "ao/session-1", Base: "main"}})
	facts := goodFacts() // project binds only org/repo
	b := replaceBroker(t, path, func() (AdoptionFacts, error) { return facts, nil })
	report := b.AdoptGrants(context.Background())
	if len(report.Retained) != 1 || len(report.Revoked) != 0 || len(report.Held) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if err := issue(b, token); err != nil {
		t.Fatalf("same capability must keep working: %v", err)
	}
	// Scope is narrowed to bound repos, never widened.
	if _, err := b.IssueToken(context.Background(), IssueRequest{SessionID: "session-1", BrokerToken: token, Repository: "org/other"}); !errors.Is(err, ErrForbiddenRepo) {
		t.Fatalf("unbound repo error = %v, want ErrForbiddenRepo", err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), token) {
		t.Fatalf("grants file exposes the capability")
	}
}

func TestAdoptGrantsRevokes(t *testing.T) {
	cases := map[string]func(*AdoptionFacts){
		"missing":      func(f *AdoptionFacts) { *f = AdoptionFacts{} },
		"terminated":   func(f *AdoptionFacts) { f.Active = false },
		"no authority": func(f *AdoptionFacts) { f.Authority = false },
		"archived":     func(f *AdoptionFacts) { f.ProjectActive = false },
		"transferred":  func(f *AdoptionFacts) { f.ProjectID = "project-2" },
		"repo unbound": func(f *AdoptionFacts) { f.Repos = nil },
		"wrong worktree branch": func(f *AdoptionFacts) {
			f.Branches = map[string]RepositoryBranch{"org/repo": {Head: "ao/someone-else", Base: "main"}}
		},
		"worktree gone": func(f *AdoptionFacts) { f.Branches = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "grants.json")
			token := registerOld(t, path, []string{"org/repo"}, map[string]RepositoryBranch{"org/repo": {Head: "ao/session-1", Base: "main"}})
			facts := goodFacts()
			mutate(&facts)
			b := replaceBroker(t, path, func() (AdoptionFacts, error) { return facts, nil })
			if report := b.AdoptGrants(context.Background()); len(report.Revoked) != 1 {
				t.Fatalf("report = %+v", report)
			}
			if err := issue(b, token); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("issue error = %v, want unauthorized", err)
			}
			// A third replacement must not resurrect it.
			again := replaceBroker(t, path, func() (AdoptionFacts, error) { return facts, nil })
			again.AdoptGrants(context.Background())
			if err := issue(again, token); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("revoked grant came back after another replacement: %v", err)
			}
		})
	}
}

func TestAdoptGrantsRestoredFileCannotReviveRevokedGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants.json")
	token := registerOld(t, path, []string{"org/repo"}, nil)
	backup, _ := os.ReadFile(path)
	facts := goodFacts()
	facts.Active = false
	b := replaceBroker(t, path, func() (AdoptionFacts, error) { return facts, nil })
	b.AdoptGrants(context.Background())
	// Operator reverts the file to the pre-revocation copy.
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	reverted := replaceBroker(t, path, func() (AdoptionFacts, error) { return facts, nil })
	reverted.AdoptGrants(context.Background())
	if err := issue(reverted, token); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("reverted file revived a revoked grant: %v", err)
	}
}

func TestAdoptGrantsHoldsOnUncertaintyAndHeals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants.json")
	token := registerOld(t, path, []string{"org/repo"}, nil)
	fail := true
	b := replaceBroker(t, path, func() (AdoptionFacts, error) {
		if fail {
			return AdoptionFacts{}, errors.New("db busy")
		}
		return goodFacts(), nil
	})
	if report := b.AdoptGrants(context.Background()); len(report.Held) != 1 {
		t.Fatalf("report = %+v", report)
	}
	err := issue(b, token) // lookup still failing: stays held, grant not destroyed
	var rej *AuthRejectionError
	if !errors.As(err, &rej) || rej.Reason != AuthRejectReasonAdoptionHeld {
		t.Fatalf("held issue error = %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("held grant must not be deleted: %v", statErr)
	}
	fail = false
	if err := issue(b, token); err != nil {
		t.Fatalf("hold should heal once facts are proven: %v", err)
	}
}

func TestAdoptGrantsHoldsWithoutResolver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants.json")
	token := registerOld(t, path, []string{"org/repo"}, nil)
	b := replaceBroker(t, path, nil)
	b.SetAdoptionResolver(nil)
	if report := b.AdoptGrants(context.Background()); len(report.Held) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if err := issue(b, token); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v", err)
	}
}

func TestAdoptGrantsPersistFailureHolds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "grants.json")
	token := registerOld(t, path, []string{"org/repo", "org/other"}, nil)
	b := replaceBroker(t, path, func() (AdoptionFacts, error) { return goodFacts(), nil })
	// Make the temp-file write fail.
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if report := b.AdoptGrants(context.Background()); len(report.Held) != 1 {
		t.Fatalf("report = %+v", report)
	}
	var rej *AuthRejectionError
	if err := issue(b, token); !errors.As(err, &rej) || rej.Reason != AuthRejectReasonAdoptionHeld {
		t.Fatalf("error = %v", err)
	}
}

func TestAdoptGrantsReadsLegacyVerifierAndRejectsStaleCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants.json")
	token := registerOld(t, path, []string{"org/repo"}, nil) // legacy: no branch bindings
	b := replaceBroker(t, path, func() (AdoptionFacts, error) { return goodFacts(), nil })
	b.AdoptGrants(context.Background())
	if err := issue(b, token); err != nil {
		t.Fatalf("legacy grant: %v", err)
	}
	var rej *AuthRejectionError
	if err := issue(b, "stale-or-foreign"); !errors.As(err, &rej) || rej.Reason != AuthRejectReasonVerifierMismatch {
		t.Fatalf("stale credential error = %v", err)
	}
}
