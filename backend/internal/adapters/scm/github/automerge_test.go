package github

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAutoMergeFactsReadsEveryPageOrFails(t *testing.T) {
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	respond := func(endless bool) *fakeGH {
		f := newFakeGH(t)
		f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Error(err)
			}
			first := req.Variables["after"] == nil
			var pr string
			switch {
			case strings.Contains(req.Query, "closingIssuesReferences"):
				pr = `{"state":"OPEN","headRefName":"ao/x-1/t","headRefOid":"` + head + `","baseRefName":"main","body":"Closes #3",
					"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":null,
					"latestOpinionatedReviews":{"nodes":[{"state":"APPROVED"},{"state":"CHANGES_REQUESTED"}]},"labels":{"nodes":[{"name":"a"}]},
					"closingIssuesReferences":{"nodes":[{"number":3,"repository":{"nameWithOwner":"Octo/Hello"},"labels":{"nodes":[{"name":"hold"}]}}]}}`
			case strings.Contains(req.Query, "comments(") && first:
				pr = `{"page":{"nodes":[{"body":"/ao hold","authorAssociation":"NONE"}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}`
			case strings.Contains(req.Query, "comments("):
				pr = `{"page":{"nodes":[{"body":"/ao hold","authorAssociation":"OWNER"}],"pageInfo":{"hasNextPage":false}}}`
			case strings.Contains(req.Query, "reviewThreads("):
				next := "false"
				if endless {
					next = "true"
				}
				pr = `{"page":{"nodes":[{"isResolved":false},{"isResolved":true}],"pageInfo":{"hasNextPage":` + next + `,"endCursor":"t"}}}`
			default:
				pr = `{"commits":{"nodes":[{"commit":{"oid":"` + head + `","statusCheckRollup":{"contexts":{
					"nodes":[{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"SKIPPED"}],"pageInfo":{"hasNextPage":false}}}}}]}}`
			}
			_, _ = io.WriteString(w, `{"data":{"repository":{"defaultBranchRef":{"name":"main"},"pullRequest":`+pr+`}}}`)
		})
		return f
	}
	ref := validMergeRequest().PR

	got, err := newProviderForTest(t, respond(false)).AutoMergeFacts(ctx(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.HeadSHA != head || !got.Open || !got.ChangesRequested || got.DefaultBranch != "main" || got.UnresolvedThreads != 1 ||
		len(got.Labels) != 2 || len(got.ClosingIssues) != 1 || got.ClosingIssues[0] != "octo/hello#3" ||
		len(got.Comments) != 2 || got.Comments[0].Trusted || !got.Comments[1].Trusted ||
		len(got.Checks) != 1 || got.Checks[0].Status != "skipped" {
		t.Fatalf("facts = %+v", got)
	}
	if _, err := newProviderForTest(t, respond(true)).AutoMergeFacts(ctx(), ref); err == nil {
		t.Fatal("a truncated thread list must fail the read")
	}
}
