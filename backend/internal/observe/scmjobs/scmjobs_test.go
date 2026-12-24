package scmjobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var (
	repoA = ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "a", Repo: "o/a"}
	repoB = ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "b", Repo: "o/b"}
)

type fakeReader struct {
	prs     []ports.SCMPRObservation
	obs     func(refs []ports.SCMPRRef) []ports.SCMObservation
	err     error
	listing int
}

func (f *fakeReader) ParseRepository(string) (ports.SCMRepo, bool) { return repoA, true }
func (f *fakeReader) RepoPRListGuard(context.Context, ports.SCMRepo, string) (ports.SCMGuardResult, error) {
	return ports.SCMGuardResult{ETag: "e1"}, f.err
}
func (f *fakeReader) ListPRsByRepo(context.Context, ports.SCMRepo, time.Time) ([]ports.SCMPRObservation, error) {
	f.listing++
	return f.prs, f.err
}
func (f *fakeReader) CommitChecksGuard(context.Context, ports.SCMRepo, string, string) (ports.SCMGuardResult, error) {
	return ports.SCMGuardResult{NotModified: true}, nil
}
func (f *fakeReader) FetchPullRequests(_ context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	if f.obs != nil {
		return f.obs(refs), nil
	}
	out := make([]ports.SCMObservation, len(refs))
	for i, r := range refs {
		out[i] = obsFor(r, "sha")
	}
	return out, nil
}
func (f *fakeReader) FetchFailedCheckLogTail(context.Context, ports.SCMRepo, ports.SCMCheckObservation) (string, error) {
	return "tail", nil
}
func (f *fakeReader) FetchReviewThreads(context.Context, ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	return ports.SCMReviewObservation{Decision: "none"}, nil
}

func obsFor(r ports.SCMPRRef, head string) ports.SCMObservation {
	return ports.SCMObservation{Fetched: true, Provider: r.Repo.Provider, Host: r.Repo.Host, Repo: r.Repo.Repo,
		PR: ports.SCMPRObservation{Number: r.Number, HeadSHA: head}}
}

func ref(repo ports.SCMRepo, n int) ports.SCMPRRef { return ports.SCMPRRef{Repo: repo, Number: n} }

func newExec(t *testing.T, r Reader) *Embedded {
	t.Helper()
	e, err := NewEmbedded(r, "gen-1")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func job(op Operation) Job {
	return Job{ID: "j1", Operation: op, SourceGeneration: "gen-1", Repo: repoA}
}

func TestValidateRejectsMalformedJobs(t *testing.T) {
	fetch := job(OpFetchPullRequests)
	fetch.PRs = []ports.SCMPRRef{ref(repoA, 1)}
	tooMany := fetch
	tooMany.PRs = make([]ports.SCMPRRef, MaxBatch+1)
	for i := range tooMany.PRs {
		tooMany.PRs[i] = ref(repoA, i+1)
	}
	misaligned := fetch
	misaligned.ExpectedHeads = []string{"a", "b"}
	tokenOnGuard := job(OpRepoPRListGuard)
	tokenOnGuard.PageToken = "x"
	noHead := job(OpCommitChecksGuard)
	unknown := job("delete_branch")
	noGen := job(OpRepoPRListGuard)
	noGen.SourceGeneration = ""
	bigPage := job(OpListPRsByRepo)
	bigPage.PageSize = MaxPageSize + 1
	two := job(OpFetchReviewThreads)
	two.PRs = []ports.SCMPRRef{ref(repoA, 1), ref(repoA, 2)}
	heads := job(OpFetchReviewThreads)
	heads.PRs = []ports.SCMPRRef{ref(repoA, 1)}
	heads.ExpectedHeads = []string{"a"}

	for name, tc := range map[string]struct {
		j    Job
		want error
	}{
		"batch too large":        {tooMany, ErrInvalidJob},
		"misaligned heads":       {misaligned, ErrInvalidJob},
		"token on guard":         {tokenOnGuard, ErrInvalidJob},
		"commit guard w/o head":  {noHead, ErrInvalidJob},
		"unknown operation":      {unknown, ErrUnknownOperation},
		"no generation":          {noGen, ErrInvalidJob},
		"page size":              {bigPage, ErrInvalidJob},
		"two review subjects":    {two, ErrInvalidJob},
		"heads on review thread": {heads, ErrInvalidJob},
	} {
		if err := tc.j.Validate(); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
	if err := fetch.Validate(); err != nil {
		t.Fatalf("valid job rejected: %v", err)
	}
}

func TestRejectsCrossRepoSubjectInJob(t *testing.T) {
	j := job(OpFetchPullRequests)
	j.PRs = []ports.SCMPRRef{ref(repoA, 1), ref(repoB, 2)}
	r := &fakeReader{}
	if _, err := newExec(t, r).Execute(context.Background(), j); !errors.Is(err, ErrCrossRepo) {
		t.Fatalf("got %v, want ErrCrossRepo", err)
	}
}

func TestRejectsCrossRepoSubstitutionInResult(t *testing.T) {
	j := job(OpFetchPullRequests)
	j.PRs = []ports.SCMPRRef{ref(repoA, 1), ref(repoA, 2)}
	for name, mutate := range map[string]func(*ports.SCMObservation){
		"other host":   func(o *ports.SCMObservation) { o.Host = "ghe.example" },
		"other number": func(o *ports.SCMObservation) { o.PR.Number = 99 },
		"other provider": func(o *ports.SCMObservation) {
			o.Provider = "gitlab"
		},
	} {
		r := &fakeReader{obs: func(refs []ports.SCMPRRef) []ports.SCMObservation {
			out := []ports.SCMObservation{obsFor(refs[0], "s"), obsFor(refs[1], "s")}
			mutate(&out[1])
			return out
		}}
		if _, err := newExec(t, r).Execute(context.Background(), j); !errors.Is(err, ErrCrossRepo) {
			t.Errorf("%s: got %v, want ErrCrossRepo", name, err)
		}
	}
}

func TestRenamedRepositoryStillAnswers(t *testing.T) {
	j := job(OpFetchPullRequests)
	j.PRs = []ports.SCMPRRef{ref(repoA, 1)}
	r := &fakeReader{obs: func(refs []ports.SCMPRRef) []ports.SCMObservation {
		o := obsFor(refs[0], "s")
		o.Repo = "o/renamed"
		return []ports.SCMObservation{o}
	}}
	res, err := newExec(t, r).Execute(context.Background(), j)
	if err != nil || !res.Observations[0].Fetched {
		t.Fatalf("rename rejected: %v %+v", err, res)
	}
}

func TestResultLengthMustAlignWithJob(t *testing.T) {
	j := job(OpFetchPullRequests)
	j.PRs = []ports.SCMPRRef{ref(repoA, 1), ref(repoA, 2)}
	r := &fakeReader{obs: func(refs []ports.SCMPRRef) []ports.SCMObservation {
		return []ports.SCMObservation{obsFor(refs[0], "s")}
	}}
	if _, err := newExec(t, r).Execute(context.Background(), j); !errors.Is(err, ErrResultMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestStaleHeadIsWithheldAsFailedRead(t *testing.T) {
	j := job(OpFetchPullRequests)
	j.PRs = []ports.SCMPRRef{ref(repoA, 1), ref(repoA, 2)}
	j.ExpectedHeads = []string{"sha", "old"}
	res, err := newExec(t, &fakeReader{}).Execute(context.Background(), j)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Observations[0].Fetched {
		t.Fatal("matching head was withheld")
	}
	got := res.Observations[1]
	if got.Fetched || !errors.Is(got.Error, ErrStaleHead) || got.PR.HeadSHA != "" || got.PR.Number != 2 {
		t.Fatalf("stale head not withheld as placeholder: %+v", got)
	}
}

func TestUnknownSourceGenerationRejected(t *testing.T) {
	j := job(OpRepoPRListGuard)
	j.SourceGeneration = "gen-0"
	r := &fakeReader{}
	if _, err := newExec(t, r).Execute(context.Background(), j); !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("got %v", err)
	}
	if r.listing != 0 {
		t.Fatal("read ran for an unknown generation")
	}
}

func prs(n int) []ports.SCMPRObservation {
	out := make([]ports.SCMPRObservation, n)
	for i := range out {
		out[i] = ports.SCMPRObservation{Number: i + 1}
	}
	return out
}

func TestListPagesAndRejectsInvalidTokens(t *testing.T) {
	r := &fakeReader{prs: prs(5)}
	e := newExec(t, r)
	j := job(OpListPRsByRepo)
	j.PageSize = 2
	var seen []int
	for pages := 0; ; pages++ {
		res, err := e.Execute(context.Background(), j)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range res.PRs {
			seen = append(seen, p.Number)
		}
		if res.NextPageToken == "" {
			break
		}
		if pages > 5 {
			t.Fatal("listing did not end")
		}
		j.PageToken = res.NextPageToken
	}
	if fmt.Sprint(seen) != "[1 2 3 4 5]" {
		t.Fatalf("got %v", seen)
	}

	first := job(OpListPRsByRepo)
	first.PageSize = 2
	res, _ := e.Execute(context.Background(), first)
	good := res.NextPageToken

	other := first
	other.Repo = repoB
	otherSize := first
	otherSize.PageSize = 3
	otherBound := first
	otherBound.UpdatedAfter = time.Unix(10, 0)
	for name, tc := range map[string]struct {
		j     Job
		token string
	}{
		"garbage":       {first, "!!!"},
		"truncated":     {first, good[:len(good)-4]},
		"tampered":      {first, good[:len(good)-1] + "A"},
		"zero offset":   {first, encodePageToken(first, 0)},
		"other repo":    {other, good},
		"other size":    {otherSize, good},
		"other bound":   {otherBound, good},
		"too long":      {first, strings.Repeat("a", maxFieldLen+1)},
		"wrong version": {first, "djIuMS5hYmM"},
	} {
		tc.j.PageToken = tc.token
		_, err := e.Execute(context.Background(), tc.j)
		if !errors.Is(err, ErrInvalidPageToken) && !errors.Is(err, ErrInvalidJob) {
			t.Errorf("%s: got %v, want invalid token", name, err)
		}
	}
}

func TestProviderFailureTravelsInEnvelope(t *testing.T) {
	boom := errors.New("rate limited")
	res, err := newExec(t, &fakeReader{err: boom}).Execute(context.Background(), job(OpRepoPRListGuard))
	if err != nil || !errors.Is(res.Err, boom) {
		t.Fatalf("got %v / %v", err, res.Err)
	}
}

func TestAdapterPreservesProviderErrorsAndAlignment(t *testing.T) {
	r := &fakeReader{prs: prs(250)}
	a := NewAdapter(newExec(t, r), r, "gen-1", "t")
	got, err := a.ListPRsByRepo(context.Background(), repoA, time.Time{})
	if err != nil || len(got) != 250 {
		t.Fatalf("listing: %d %v", len(got), err)
	}
	refs := []ports.SCMPRRef{ref(repoA, 1), ref(repoB, 2), ref(repoB, 3), ref(repoA, 4)}
	obs, err := a.FetchPullRequests(context.Background(), refs)
	if err != nil || len(obs) != 4 {
		t.Fatal(err, len(obs))
	}
	for i, o := range obs {
		if o.PR.Number != refs[i].Number || o.Repo != refs[i].Repo.Repo {
			t.Fatalf("obs %d answers %s#%d", i, o.Repo, o.PR.Number)
		}
	}
	boom := &rl{}
	r.err = boom
	if _, err := a.RepoPRListGuard(context.Background(), repoA, ""); !errors.Is(err, boom) {
		t.Fatalf("provider error lost: %v", err)
	}
	var hinted interface{ GetRetryAfter() time.Duration }
	if !errors.As(err0(a.RepoPRListGuard(context.Background(), repoA, "")), &hinted) {
		t.Fatal("retry hint lost")
	}
}

type rl struct{}

func (*rl) Error() string                          { return "rl" }
func (*rl) GetRetryAfter() time.Duration           { return time.Minute }
func (*rl) GetResetAt() time.Time                  { return time.Time{} }
func err0(_ ports.SCMGuardResult, err error) error { return err }

type wrongEcho struct{ Executor }

func (w wrongEcho) Execute(ctx context.Context, j Job) (Result, error) {
	r, err := w.Executor.Execute(ctx, j)
	r.JobID = "other"
	return r, err
}

func TestAdapterRejectsAnswerToAnotherJob(t *testing.T) {
	r := &fakeReader{}
	a := NewAdapter(wrongEcho{newExec(t, r)}, r, "gen-1", "t")
	if _, err := a.RepoPRListGuard(context.Background(), repoA, ""); !errors.Is(err, ErrResultMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestAdapterSurfacesRejectionAndUnknownSource(t *testing.T) {
	r := &fakeReader{}
	a := NewAdapter(newExec(t, r), r, "gen-9", "t")
	if _, err := a.RepoPRListGuard(context.Background(), repoA, ""); !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("got %v", err)
	}
}

type panicky struct{}

func (panicky) Execute(context.Context, Job) (Result, error) { panic("bad candidate") }

func TestShadowNeverChangesThePrimaryAnswer(t *testing.T) {
	r := &fakeReader{prs: prs(2)}
	primary := newExec(t, r)
	other := &fakeReader{prs: prs(3)}
	var got []Comparison
	for name, tc := range map[string]struct {
		cand      Executor
		wantMatch bool
		wantErr   bool
	}{
		"identical": {newExec(t, &fakeReader{prs: prs(2)}), true, false},
		"differs":   {newExec(t, other), false, false},
		"panics":    {panicky{}, false, true},
		"no answer": {nil, false, false},
	} {
		got = nil
		s := &Shadow{Primary: primary, Candidate: tc.cand, Record: func(c Comparison) { got = append(got, c) }}
		res, err := s.Execute(context.Background(), job(OpListPRsByRepo))
		if err != nil || len(res.PRs) != 2 {
			t.Fatalf("%s: primary answer changed: %v %d", name, err, len(res.PRs))
		}
		if tc.cand == nil {
			if len(got) != 0 {
				t.Errorf("%s: recorded without a candidate", name)
			}
			continue
		}
		if len(got) != 1 || got[0].Match != tc.wantMatch || (got[0].CandidateErr != "") != tc.wantErr {
			t.Errorf("%s: %+v", name, got)
		}
		if got[0].JobID != "j1" || got[0].PrimaryDigest == "" {
			t.Errorf("%s: incomplete record %+v", name, got[0])
		}
	}
}

func TestShadowIgnoresReadTimestampsButNotFacts(t *testing.T) {
	j := job(OpFetchPullRequests)
	j.PRs = []ports.SCMPRRef{ref(repoA, 1)}
	mk := func(at time.Time, head string) Executor {
		return newExec(t, &fakeReader{obs: func(refs []ports.SCMPRRef) []ports.SCMObservation {
			o := obsFor(refs[0], head)
			o.ObservedAt = at
			return []ports.SCMObservation{o}
		}})
	}
	var c Comparison
	rec := func(x Comparison) { c = x }
	(&Shadow{Primary: mk(time.Unix(1, 0), "h"), Candidate: mk(time.Unix(2, 0), "h"), Record: rec}).Execute(context.Background(), j)
	if !c.Match {
		t.Fatal("observation timestamp counted as a difference")
	}
	(&Shadow{Primary: mk(time.Unix(1, 0), "h"), Candidate: mk(time.Unix(1, 0), "h2"), Record: rec}).Execute(context.Background(), j)
	if c.Match {
		t.Fatal("head difference not detected")
	}
}

type recordingReader struct {
	*fakeReader
	repos []ports.SCMRepo
}

func (r *recordingReader) RepoPRListGuard(ctx context.Context, repo ports.SCMRepo, etag string) (ports.SCMGuardResult, error) {
	r.repos = append(r.repos, repo)
	return r.fakeReader.RepoPRListGuard(ctx, repo, etag)
}

func TestGitLabJobsReachTheProviderUnchanged(t *testing.T) {
	gl := ports.SCMRepo{Provider: "gitlab", Host: "gitlab.example", Owner: "g", Name: "p", Repo: "g/p"}
	r := &recordingReader{fakeReader: &fakeReader{}}
	j := job(OpRepoPRListGuard)
	j.Repo = gl
	if _, err := newExec(t, r).Execute(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if len(r.repos) != 1 || r.repos[0] != gl {
		t.Fatalf("provider saw %+v", r.repos)
	}
}

type blocked struct{ release chan struct{} }

func (b blocked) Execute(context.Context, Job) (Result, error) {
	<-b.release // ignores its context
	return Result{}, nil
}

func TestShadowTimeoutBoundsACandidateThatIgnoresItsContext(t *testing.T) {
	b := blocked{release: make(chan struct{})}
	defer close(b.release)
	var got []Comparison
	s := &Shadow{Primary: newExec(t, &fakeReader{}), Candidate: b, Timeout: 20 * time.Millisecond,
		Record: func(c Comparison) { got = append(got, c) }}
	start := time.Now()
	res, err := s.Execute(context.Background(), job(OpRepoPRListGuard))
	if err != nil || res.Guard.ETag != "e1" {
		t.Fatalf("primary answer changed: %v %+v", err, res)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("shadow waited for a blocked candidate")
	}
	if len(got) != 1 || got[0].Match || !strings.Contains(got[0].CandidateErr, "timed out") {
		t.Fatalf("timeout not recorded: %+v", got)
	}
}

func TestShadowCapsOutstandingCandidateRuns(t *testing.T) {
	b := blocked{release: make(chan struct{})}
	var got []Comparison
	s := &Shadow{Primary: newExec(t, &fakeReader{}), Candidate: b, Timeout: 10 * time.Millisecond, MaxOutstanding: 2,
		Record: func(c Comparison) { got = append(got, c) }}
	for i := 0; i < 5; i++ {
		if _, err := s.Execute(context.Background(), job(OpRepoPRListGuard)); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.outstanding.Load(); n != 2 {
		t.Fatalf("outstanding candidate runs = %d, want capped at 2", n)
	}
	if len(got) != 5 {
		t.Fatalf("every call must record a comparison, got %d", len(got))
	}
	for i, c := range got {
		skipped := strings.Contains(c.CandidateErr, "skipped")
		if c.Match || (i < 2) == skipped {
			t.Fatalf("call %d: %+v", i, c)
		}
	}
	close(b.release)
	deadline := time.Now().Add(2 * time.Second)
	for s.outstanding.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.outstanding.Load() != 0 {
		t.Fatal("outstanding count did not drain after the candidate returned")
	}
}

func TestCheckResultAnswerShape(t *testing.T) {
	job := Job{ID: "j", Operation: OpRepoPRListGuard, SourceGeneration: "g", Repo: repoA}
	echo := Result{JobID: "j", Operation: OpRepoPRListGuard, SourceGeneration: "g"}

	// A provider failure drops every answer field the peer attached.
	failed := echo
	failed.Err = errors.New("boom")
	failed.Guard = ports.SCMGuardResult{ETag: "x"}
	failed.Review = ports.SCMReviewObservation{Decision: "approved"}
	failed.LogTail = "tail"
	failed.PRs = []ports.SCMPRObservation{{Number: 1}}
	got, err := CheckResult(job, failed)
	if err != nil || got.Err == nil || got.Guard != (ports.SCMGuardResult{}) || got.LogTail != "" || got.PRs != nil || got.Review.Decision != "" {
		t.Fatalf("answers survived a provider error: %v %+v", err, got)
	}

	for name, mut := range map[string]func(*Result){
		"review":  func(r *Result) { r.Review = ports.SCMReviewObservation{Decision: "approved"} },
		"logtail": func(r *Result) { r.LogTail = "x" },
		"listing": func(r *Result) { r.PRs = []ports.SCMPRObservation{{Number: 1}} },
	} {
		r := echo
		mut(&r)
		if _, err := CheckResult(job, r); !errors.Is(err, ErrResultMismatch) {
			t.Fatalf("%s on a guard result accepted: %v", name, err)
		}
	}
	logJob := Job{ID: "j", Operation: OpFetchFailedCheckLogTail, SourceGeneration: "g", Repo: repoA, Check: ports.SCMCheckObservation{Name: "ci"}}
	r := Result{JobID: "j", Operation: OpFetchFailedCheckLogTail, SourceGeneration: "g", Guard: ports.SCMGuardResult{ETag: "x"}}
	if _, err := CheckResult(logJob, r); !errors.Is(err, ErrResultMismatch) {
		t.Fatalf("guard on a log result accepted: %v", err)
	}
}
