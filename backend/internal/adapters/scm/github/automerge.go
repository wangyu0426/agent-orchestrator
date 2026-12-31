package github

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.SCMAutoMergeReader = (*Provider)(nil)

// autoMergeMaxPages bounds each paged list. Past it the read fails, so a PR too
// large to inspect completely is never merged unattended.
const autoMergeMaxPages = 10

const autoMergeQuery = `query($owner:String!,$repo:String!,$number:Int!){
  repository(owner:$owner,name:$repo){
    defaultBranchRef{ name }
    pullRequest(number:$number){
      state isDraft isCrossRepository mergeable mergeStateStatus
      headRefName headRefOid baseRefName body reviewDecision
      latestOpinionatedReviews(first:100,writersOnly:true){ nodes{ state } pageInfo{ hasNextPage } }
      labels(first:100){ nodes{ name } pageInfo{ hasNextPage } }
      closingIssuesReferences(first:50){ nodes{
        number repository{ nameWithOwner }
        labels(first:100){ nodes{ name } pageInfo{ hasNextPage } }
      } pageInfo{ hasNextPage } }
    }
  }
}`

const autoMergePageQuery = `query($owner:String!,$repo:String!,$number:Int!,$after:String){
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){ CONNECTION }
  }
}`

const (
	autoMergeCommentsConnection = `page: comments(first:100,after:$after){
  nodes{ body createdAt authorAssociation } pageInfo{ hasNextPage endCursor } }`
	autoMergeThreadsConnection = `page: reviewThreads(first:100,after:$after){
  nodes{ isResolved } pageInfo{ hasNextPage endCursor } }`
	autoMergeChecksConnection = `commits(last:1){ nodes{ commit{ oid statusCheckRollup{
  contexts(first:100,after:$after){
    nodes{ __typename ... on CheckRun { CHECK_FIELDS } ... on StatusContext { context state targetUrl } }
    pageInfo{ hasNextPage endCursor }
  } } } } }`
)

// AutoMergeFacts reads the gate facts for one PR, bypassing every cache.
func (p *Provider) AutoMergeFacts(ctx context.Context, ref ports.SCMPRRef) (ports.SCMAutoMergeFacts, error) {
	var out ports.SCMAutoMergeFacts
	if p == nil || p.client == nil {
		return out, fmt.Errorf("github scm: auto-merge provider is not configured")
	}
	vars := map[string]any{"owner": ref.Repo.Owner, "repo": ref.Repo.Name, "number": ref.Number}
	data, err := p.client.doGraphQL(ctx, autoMergeQuery, vars)
	if err != nil {
		return out, fmt.Errorf("github scm: read auto-merge facts: %w", err)
	}
	repo, _ := data["repository"].(map[string]any)
	pr, _ := repo["pullRequest"].(map[string]any)
	if pr == nil {
		return out, fmt.Errorf("%w: pull request not found in graphql response", ports.ErrSCMNotFound)
	}
	defaultBranch, _ := repo["defaultBranchRef"].(map[string]any)
	out = ports.SCMAutoMergeFacts{
		HeadSHA:         str(pr["headRefOid"]),
		Open:            strings.EqualFold(str(pr["state"]), "OPEN"),
		Draft:           boolv(pr["isDraft"]),
		CrossRepository: boolv(pr["isCrossRepository"]),
		SourceBranch:    str(pr["headRefName"]),
		BaseBranch:      str(pr["baseRefName"]),
		DefaultBranch:   str(defaultBranch["name"]),
		Body:            str(pr["body"]),
		Mergeable:       str(pr["mergeable"]),
		MergeState:      str(pr["mergeStateStatus"]),
	}

	// reviewDecision alone can be empty where no review is required.
	out.ChangesRequested = reviewDecisionFromGraphQL(pr) == domain.ReviewChangesRequest
	reviews, ok := pr["latestOpinionatedReviews"].(map[string]any)
	if !ok || pageInfoHasMore(reviews) {
		return out, fmt.Errorf("github scm: reviews could not be inspected completely")
	}
	for _, review := range nodes(reviews["nodes"]) {
		if strings.EqualFold(str(review["state"]), "CHANGES_REQUESTED") {
			out.ChangesRequested = true
		}
	}

	addLabels := func(owner map[string]any) error {
		labels, _ := owner["labels"].(map[string]any)
		if pageInfoHasMore(labels) {
			return fmt.Errorf("github scm: too many labels to inspect")
		}
		for _, label := range nodes(labels["nodes"]) {
			out.Labels = append(out.Labels, str(label["name"]))
		}
		return nil
	}
	if err := addLabels(pr); err != nil {
		return out, err
	}
	closing, _ := pr["closingIssuesReferences"].(map[string]any)
	if pageInfoHasMore(closing) {
		return out, fmt.Errorf("github scm: too many closing issues to inspect")
	}
	for _, issue := range nodes(closing["nodes"]) {
		if name := repoNameWithOwner(issue["repository"]); name != "" {
			out.ClosingIssues = append(out.ClosingIssues, strings.ToLower(name)+"#"+strconv.Itoa(int(num(issue["number"]))))
		}
		if err := addLabels(issue); err != nil {
			return out, err
		}
	}

	page := func(connection string, visit func(pr map[string]any) (map[string]any, error)) error {
		query := strings.Replace(autoMergePageQuery, "CONNECTION", connection, 1)
		var after any
		for range autoMergeMaxPages {
			data, err := p.client.doGraphQL(ctx, query, map[string]any{
				"owner": ref.Repo.Owner, "repo": ref.Repo.Name, "number": ref.Number, "after": after,
			})
			if err != nil {
				return fmt.Errorf("github scm: read auto-merge facts: %w", err)
			}
			repo, _ := data["repository"].(map[string]any)
			pr, _ := repo["pullRequest"].(map[string]any)
			if pr == nil {
				return fmt.Errorf("%w: pull request not found in graphql response", ports.ErrSCMNotFound)
			}
			conn, err := visit(pr)
			if err != nil {
				return err
			}
			if !pageInfoHasMore(conn) {
				return nil
			}
			info, _ := conn["pageInfo"].(map[string]any)
			if after = str(info["endCursor"]); after == "" {
				break
			}
		}
		return fmt.Errorf("github scm: pull request is too large to inspect completely")
	}
	if err := page(autoMergeCommentsConnection, func(pr map[string]any) (map[string]any, error) {
		conn, ok := pr["page"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("github scm: comments missing from response")
		}
		for _, c := range nodes(conn["nodes"]) {
			association := strings.ToUpper(str(c["authorAssociation"]))
			out.Comments = append(out.Comments, ports.SCMAutoMergeComment{
				Trusted:   association == "OWNER" || association == "MEMBER" || association == "COLLABORATOR",
				Body:      str(c["body"]),
				CreatedAt: parseGitHubTime(str(c["createdAt"])),
			})
		}
		return conn, nil
	}); err != nil {
		return out, err
	}
	if err := page(autoMergeThreadsConnection, func(pr map[string]any) (map[string]any, error) {
		conn, ok := pr["page"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("github scm: review threads missing from response")
		}
		for _, thread := range nodes(conn["nodes"]) {
			if !boolv(thread["isResolved"]) {
				out.UnresolvedThreads++
			}
		}
		return conn, nil
	}); err != nil {
		return out, err
	}
	checks := strings.Replace(autoMergeChecksConnection, "CHECK_FIELDS", checkRunFields, 1)
	var checkNodes []any
	if err := page(checks, func(pr map[string]any) (map[string]any, error) {
		if latestCommitOID(pr) != out.HeadSHA {
			return nil, fmt.Errorf("github scm: pull request head moved during the read")
		}
		conn := statusContexts(pr)
		raw, _ := conn["nodes"].([]any)
		checkNodes = append(checkNodes, raw...)
		return conn, nil
	}); err != nil {
		return out, err
	}
	out.Checks = scmChecksFromGraphQL(map[string]any{"commits": map[string]any{"nodes": []any{
		map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{
			"contexts": map[string]any{"nodes": checkNodes},
		}}},
	}}})
	return out, nil
}
