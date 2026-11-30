package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/cli/go-gh/v2/pkg/repository"
	"github.com/supernovae/swarmos/internal/gitcredential"
)

type GitHubTracker struct {
	owner           string
	repo            string
	client          *api.RESTClient
	ciClient        *api.RESTClient
	inventoryClient *api.RESTClient
}

// ResolveGitHubToken returns the configured GitHub API token in precedence order:
// SWARM_GITHUB_TOKEN -> SWARM_GITHUB_TOKEN_COMMAND -> GH_TOKEN -> GITHUB_TOKEN.
func ResolveGitHubToken() (string, string, error) {
	return gitcredential.GitHubToken()
}

func NewGitHubTracker(repoOverride string) (*GitHubTracker, error) {
	var owner, name string
	if repoOverride == "" {
		repoOverride = os.Getenv("SWARM_REPO")
	}
	if repoOverride != "" {
		parts := strings.Split(repoOverride, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("invalid repo format %q: expected owner/repo", repoOverride)
		}
		owner, name = parts[0], parts[1]
	} else {
		r, err := repository.Current()
		if err != nil {
			return nil, fmt.Errorf("could not resolve current GitHub repository (use tracker: local in .swarm/config.yaml or --repo owner/repo): %w", err)
		}
		owner, name = r.Owner, r.Name
	}

	token, source, err := ResolveGitHubToken()
	if err != nil {
		return nil, err
	}
	options, ciOptions, inventoryOptions := githubClientOptions(token, source)
	client, err := api.NewRESTClient(options)

	if err != nil {
		return nil, fmt.Errorf("failed to initialize GitHub REST client (set SWARM_GITHUB_TOKEN_COMMAND, SWARM_GITHUB_TOKEN, or GH_TOKEN, or run gh auth login): %w", err)
	}
	// Evidence has a separate transport policy so storage redirects never
	// affect ordinary repository requests or enable verbose signed-URL logging.
	ciClient, err := api.NewRESTClient(ciOptions)
	if err != nil {
		return nil, errors.New("failed to initialize CI evidence client")
	}
	inventoryClient, err := newInventoryRESTClient(inventoryOptions)
	if err != nil {
		return nil, errors.New("failed to initialize storage inventory client")
	}
	return &GitHubTracker{owner: owner, repo: name, client: client, ciClient: ciClient, inventoryClient: inventoryClient}, nil
}

const githubRequestTimeout = time.Minute

func githubClientOptions(token, source string) (api.ClientOptions, api.ClientOptions, api.ClientOptions) {
	options := api.ClientOptions{Timeout: githubRequestTimeout}
	options.Transport = githubRetryTransport{base: http.DefaultTransport}
	if token != "" && (source == "SWARM_GITHUB_TOKEN" || source == gitcredential.TokenCommandEnv) {
		host := strings.TrimSpace(os.Getenv("GH_HOST"))
		if host == "" {
			host = "github.com"
		}
		options.Host = host
		options.AuthToken = token
	}
	ciOptions := options
	ciOptions.CheckRedirect = ciRedirect
	ciOptions.LogIgnoreEnv = true
	inventoryOptions := ciOptions
	inventoryOptions.Transport = nil
	return options, ciOptions, inventoryOptions
}

func NewGitHubTrackerWithClient(owner, repo string, client *api.RESTClient) *GitHubTracker {
	return &GitHubTracker{
		owner:  owner,
		repo:   repo,
		client: client,
	}
}

// NewGitHubTrackerWithTransport builds a GitHubTracker with an explicit token
// and base HTTP transport wrapped in githubRetryTransport, without reading
// process-wide credential caches or host gh auth.
func NewGitHubTrackerWithTransport(owner, repo, token string, base http.RoundTripper) (*GitHubTracker, error) {
	if base == nil {
		base = http.DefaultTransport
	}
	client, err := api.NewRESTClient(api.ClientOptions{
		Host:      "github.com",
		AuthToken: token,
		Timeout:   githubRequestTimeout,
		Transport: githubRetryTransport{base: base},
	})
	if err != nil {
		return nil, err
	}
	inventory, err := newInventoryRESTClient(api.ClientOptions{
		Host: "github.com", AuthToken: token, Timeout: githubRequestTimeout, Transport: base,
	})
	if err != nil {
		return nil, err
	}
	return &GitHubTracker{owner: owner, repo: repo, client: client, inventoryClient: inventory}, nil
}

func (g *GitHubTracker) UpstreamRepo() string {
	return g.owner + "/" + g.repo
}

// VerifyUpstreamRepository confirms the tracker is connected to the source
// repository rather than a personal fork with an independent issue ledger.
func (g *GitHubTracker) VerifyUpstreamRepository(ctx context.Context, fetchURL, pushURL string) error {
	for _, remote := range []string{fetchURL, pushURL} {
		matched := false
		for _, prefix := range []string{"https://github.com/", "http://github.com/", "git@github.com:", "ssh://git@github.com/"} {
			if slug, ok := strings.CutPrefix(strings.TrimSuffix(remote, ".git"), prefix); ok && strings.EqualFold(slug, g.UpstreamRepo()) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("policy refresh requires Git fetch and push destinations for %s", g.UpstreamRepo())
		}
	}
	var repo struct {
		FullName string `json:"full_name"`
		Fork     *bool  `json:"fork"`
	}
	path := "repos/" + url.PathEscape(g.owner) + "/" + url.PathEscape(g.repo)
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &repo); err != nil {
		return fmt.Errorf("verify upstream repository: %w", err)
	}
	if repo.Fork == nil || *repo.Fork || !strings.EqualFold(repo.FullName, g.UpstreamRepo()) {
		return fmt.Errorf("policy refresh requires a verified non-fork GitHub repository")
	}
	return nil
}

func (g *GitHubTracker) RESTClient() *api.RESTClient {
	return g.client
}

func (g *GitHubTracker) VerifyForkRepository(ctx context.Context, forkSlug, expectedOwner string, requirePush bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	forkSlug = strings.TrimSpace(forkSlug)
	parts := strings.Split(forkSlug, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", fmt.Errorf("invalid fork repository %q: expected owner/repo", forkSlug)
	}
	if expectedOwner != "" && !strings.EqualFold(parts[0], expectedOwner) {
		return "", fmt.Errorf("fork repository %q owner %q does not match authenticated user %q", forkSlug, parts[0], expectedOwner)
	}
	path := fmt.Sprintf("repos/%s/%s", url.PathEscape(parts[0]), url.PathEscape(parts[1]))
	var resp struct {
		FullName string `json:"full_name"`
		Name     string `json:"name"`
		Fork     bool   `json:"fork"`
		Owner    struct {
			Login string `json:"login"`
		} `json:"owner"`
		Source struct {
			FullName string `json:"full_name"`
		} `json:"source"`
		Permissions *struct {
			Push  bool `json:"push"`
			Admin bool `json:"admin"`
		} `json:"permissions,omitempty"`
	}
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &resp); err != nil {
		return "", fmt.Errorf("verify fork repository %q: %w", forkSlug, err)
	}
	if !resp.Fork {
		return "", fmt.Errorf("repository %q is not a GitHub fork", forkSlug)
	}
	upstream := g.UpstreamRepo()
	if !strings.EqualFold(resp.Source.FullName, upstream) {
		return "", fmt.Errorf("fork repository %q source %q does not match upstream %q", forkSlug, resp.Source.FullName, upstream)
	}
	if expectedOwner != "" && !strings.EqualFold(resp.Owner.Login, expectedOwner) {
		return "", fmt.Errorf("fork repository %q owner %q does not match %q", forkSlug, resp.Owner.Login, expectedOwner)
	}
	if requirePush {
		if resp.Permissions == nil || (!resp.Permissions.Push && !resp.Permissions.Admin) {
			return "", fmt.Errorf("authenticated user lacks push permission on fork repository %q", forkSlug)
		}
	}
	canonical := strings.TrimSpace(resp.FullName)
	if canonical == "" && resp.Owner.Login != "" && resp.Name != "" {
		canonical = resp.Owner.Login + "/" + resp.Name
	}
	if canonical == "" {
		canonical = forkSlug
	}
	return canonical, nil
}

// VerifyPlanReviewFork admits only explicitly public personal forks for the
// upstream review-only path. It deliberately does not change worker fork policy.
func (g *GitHubTracker) VerifyPlanReviewFork(ctx context.Context, slug, expectedOwner string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || expectedOwner == "" {
		return "", fmt.Errorf("plan review requires a canonical personal fork repository and owner")
	}
	var repo struct {
		FullName string `json:"full_name"`
		Fork     *bool  `json:"fork"`
		Private  *bool  `json:"private"`
		Owner    struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"owner"`
		Source struct {
			FullName string `json:"full_name"`
		} `json:"source"`
	}
	path := "repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &repo); err != nil {
		return "", fmt.Errorf("verify plan review fork: %w", err)
	}
	if repo.Fork == nil || !*repo.Fork || repo.Private == nil || *repo.Private || repo.Owner.Type != "User" ||
		!strings.EqualFold(repo.FullName, slug) || !strings.EqualFold(repo.FullName, repo.Owner.Login+"/"+parts[1]) ||
		!strings.EqualFold(repo.Owner.Login, expectedOwner) || !strings.EqualFold(repo.Source.FullName, g.UpstreamRepo()) {
		return "", fmt.Errorf("plan review requires an explicitly public personal fork of %s with canonical owner/source metadata", g.UpstreamRepo())
	}
	return repo.FullName, nil
}

func (g *GitHubTracker) BackendName() string {
	return fmt.Sprintf("github (%s/%s)", g.owner, g.repo)
}

func (g *GitHubTracker) CurrentUser(ctx context.Context) (string, error) {
	var resp struct {
		Login string `json:"login"`
	}
	if err := g.client.DoWithContext(ctx, "GET", "user", nil, &resp); err != nil {
		return "", fmt.Errorf("failed to fetch current GitHub user: %w", err)
	}
	return resp.Login, nil
}

func (g *GitHubTracker) Authorize(ctx context.Context, permission string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if permission != "approve-task" && permission != "review-human" && permission != "review-agent" && permission != "create-epic" && permission != "create-parent" && permission != "edit-task" {
		return fmt.Errorf("unknown permission %q", permission)
	}
	var me struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	if err := g.client.DoWithContext(ctx, "GET", "user", nil, &me); err != nil {
		return fmt.Errorf("github authorization identity: %w", err)
	}
	if (permission == "review-human" || permission == "review-agent") && strings.TrimSpace(me.Login) == "" {
		return fmt.Errorf("github authorization requires a nonempty authenticated identity")
	}
	if permission == "review-human" && strings.EqualFold(me.Type, "bot") {
		return fmt.Errorf("bot account %q cannot provide human review", me.Login)
	}
	var collaborator struct {
		Permission string `json:"permission"`
	}
	path := fmt.Sprintf("repos/%s/%s/collaborators/%s/permission", g.owner, g.repo, url.PathEscape(me.Login))
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &collaborator); err != nil {
		return fmt.Errorf("github authorization permission: %w", err)
	}
	perm := strings.ToLower(collaborator.Permission)
	if permission == "create-epic" || permission == "create-parent" {
		switch perm {
		case "admin", "maintain":
			return nil
		default:
			return fmt.Errorf("github actor %q lacks maintainer/admin permission for %s", me.Login, permission)
		}
	}
	switch perm {
	case "admin", "maintain", "write":
		return nil
	default:
		return fmt.Errorf("github actor %q lacks write permission for %s", me.Login, permission)
	}
}

type ghIssueTypeResponse struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	IsEnabled *bool  `json:"is_enabled,omitempty"`
}

func (g *GitHubTracker) CheckIssueType(ctx context.Context, issueType string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsEpicIssueType(issueType) {
		return fmt.Errorf("unsupported issue type %q (only \"Epic\" is supported)", issueType)
	}
	path := fmt.Sprintf("repos/%s/%s/issue-types", g.owner, g.repo)
	var types []ghIssueTypeResponse
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &types); err != nil {
		return fmt.Errorf("github issue types unavailable on %s/%s (use swarm issue parent create or apply a plan without --epic): %w", g.owner, g.repo, err)
	}
	for _, t := range types {
		if IsEpicIssueType(t.Name) && (t.IsEnabled == nil || *t.IsEnabled) {
			return nil
		}
	}
	return fmt.Errorf("github issue type \"Epic\" is not enabled on %s/%s; use swarm issue parent create or apply a plan without --epic", g.owner, g.repo)
}

type ghIssueResponse struct {
	StateReason       string    `json:"state_reason"`
	ID                int64     `json:"id"`
	Number            int       `json:"number"`
	Title             string    `json:"title"`
	Body              string    `json:"body"`
	State             string    `json:"state"`
	HTMLURL           string    `json:"html_url"`
	AuthorAssociation string    `json:"author_association"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	Type              *struct {
		Name string `json:"name"`
	} `json:"type,omitempty"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request,omitempty"`
}

func convertGHIssue(r ghIssueResponse) *Issue {
	var labels []string
	for _, l := range r.Labels {
		labels = append(labels, l.Name)
	}
	var assignees []string
	for _, a := range r.Assignees {
		assignees = append(assignees, a.Login)
	}
	var issueType string
	if r.Type != nil {
		issueType = r.Type.Name
	}
	return &Issue{
		IsPullRequest:     r.PullRequest != nil,
		Number:            r.Number,
		Title:             r.Title,
		Body:              r.Body,
		State:             r.State,
		StateReason:       r.StateReason,
		Type:              issueType,
		Labels:            labels,
		Assignees:         assignees,
		Author:            r.User.Login,
		AuthorAssociation: r.AuthorAssociation,
		HTMLURL:           r.HTMLURL,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func (g *GitHubTracker) GetIssue(ctx context.Context, number int) (*Issue, error) {
	var resp ghIssueResponse
	path := fmt.Sprintf("repos/%s/%s/issues/%d", g.owner, g.repo, number)
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &resp); err != nil {
		return nil, fmt.Errorf("github GetIssue #%d: %w", number, err)
	}
	return convertGHIssue(resp), nil
}

func (g *GitHubTracker) CreateIssue(ctx context.Context, title, body string, labels []string) (*Issue, error) {
	payload := map[string]any{
		"title":  title,
		"body":   body,
		"labels": labels,
	}
	raw, _ := json.Marshal(payload)
	var resp ghIssueResponse
	path := fmt.Sprintf("repos/%s/%s/issues", g.owner, g.repo)
	if err := g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &resp); err != nil {
		if status := httpErrorStatusCode(err); status >= 400 && status < 500 && status != 408 {
			return nil, fmt.Errorf("%w: github CreateIssue: %w", ErrIssueNotCreated, err)
		}
		return nil, fmt.Errorf("github CreateIssue: %w", err)
	}
	return convertGHIssue(resp), nil
}

func (g *GitHubTracker) CreateTypedIssue(ctx context.Context, title, body string, labels []string, issueType string) (*Issue, error) {
	if IsEpicIssueType(issueType) {
		if err := g.Authorize(ctx, "create-epic"); err != nil {
			return nil, err
		}
	}
	if err := g.CheckIssueType(ctx, issueType); err != nil {
		return nil, err
	}
	canonicalType := "Epic"
	payload := map[string]any{
		"title":  title,
		"body":   body,
		"labels": labels,
		"type":   canonicalType,
	}
	raw, _ := json.Marshal(payload)
	var resp ghIssueResponse
	path := fmt.Sprintf("repos/%s/%s/issues", g.owner, g.repo)
	if err := g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &resp); err != nil {
		return nil, fmt.Errorf("github CreateTypedIssue (%s): %w", canonicalType, err)
	}
	iss := convertGHIssue(resp)
	if !IsEpicIssueType(iss.Type) {
		return nil, fmt.Errorf("github CreateTypedIssue (%s): response did not confirm issue type %q (got %q)", canonicalType, canonicalType, iss.Type)
	}
	return iss, nil
}

func httpErrorStatusCode(err error) int {
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		return httpErr.StatusCode
	}
	return 0
}

func (g *GitHubTracker) ParentIssueNumber(ctx context.Context, childNumber int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if childNumber <= 0 {
		return 0, fmt.Errorf("invalid child issue number %d", childNumber)
	}
	var resp ghIssueResponse
	path := fmt.Sprintf("repos/%s/%s/issues/%d/parent", g.owner, g.repo, childNumber)
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &resp); err != nil {
		if httpErrorStatusCode(err) == http.StatusNotFound {
			return 0, nil
		}
		return 0, fmt.Errorf("github ParentIssueNumber #%d: %w", childNumber, err)
	}
	if resp.HTMLURL != "" {
		ref, err := IssueReference(resp.HTMLURL)
		if err != nil || ref.Number != resp.Number || !strings.EqualFold(ref.Owner+"/"+ref.Repo, g.UpstreamRepo()) {
			return 0, fmt.Errorf("github parent of issue #%d has a conflicting repository or issue identity", childNumber)
		}
	}
	if resp.Number <= 0 {
		return 0, fmt.Errorf("github parent of issue #%d has no issue number", childNumber)
	}
	return resp.Number, nil
}

func (g *GitHubTracker) ListSubIssues(ctx context.Context, parentNumber int) ([]*Issue, error) {
	if parentNumber <= 0 {
		return nil, fmt.Errorf("invalid parent issue number %d", parentNumber)
	}
	var out []*Issue
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := fmt.Sprintf("repos/%s/%s/issues/%d/sub_issues?per_page=100&page=%d", g.owner, g.repo, parentNumber, page)
		var rows []ghIssueResponse
		if err := g.client.DoWithContext(ctx, "GET", path, nil, &rows); err != nil {
			return nil, fmt.Errorf("github ListSubIssues #%d page %d: %w", parentNumber, page, err)
		}
		for _, row := range rows {
			out = append(out, convertGHIssue(row))
		}
		if len(rows) < 100 {
			return out, nil
		}
	}
}

func (g *GitHubTracker) LinkSubIssue(ctx context.Context, parentNumber, childNumber int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if parentNumber <= 0 || childNumber <= 0 {
		return fmt.Errorf("invalid parent #%d or child #%d issue number", parentNumber, childNumber)
	}
	if parentNumber == childNumber {
		return fmt.Errorf("issue #%d cannot be linked as a sub-issue of itself", childNumber)
	}
	if _, err := g.GetIssue(ctx, parentNumber); err != nil {
		return fmt.Errorf("github LinkSubIssue parent #%d: %w", parentNumber, err)
	}
	var childResp ghIssueResponse
	childPath := fmt.Sprintf("repos/%s/%s/issues/%d", g.owner, g.repo, childNumber)
	if err := g.client.DoWithContext(ctx, "GET", childPath, nil, &childResp); err != nil {
		return fmt.Errorf("github LinkSubIssue child #%d: %w", childNumber, err)
	}
	if childResp.ID <= 0 {
		return fmt.Errorf("github LinkSubIssue child #%d missing database id", childNumber)
	}
	existingParent, err := g.ParentIssueNumber(ctx, childNumber)
	if err != nil {
		return err
	}
	if existingParent == parentNumber {
		return nil
	}
	if existingParent != 0 {
		return fmt.Errorf("issue #%d is already linked to parent issue #%d (cannot link to #%d)", childNumber, existingParent, parentNumber)
	}
	raw, _ := json.Marshal(map[string]any{"sub_issue_id": childResp.ID})
	subPath := fmt.Sprintf("repos/%s/%s/issues/%d/sub_issues", g.owner, g.repo, parentNumber)
	var subResp any
	if err := g.client.DoWithContext(ctx, "POST", subPath, bytes.NewReader(raw), &subResp); err != nil {
		return fmt.Errorf("github LinkSubIssue #%d -> #%d: %w", parentNumber, childNumber, err)
	}
	return nil
}
func (g *GitHubTracker) UpdateIssueBody(ctx context.Context, number int, body string) (*Issue, error) {
	raw, _ := json.Marshal(map[string]any{"body": body})
	var resp ghIssueResponse
	path := fmt.Sprintf("repos/%s/%s/issues/%d", g.owner, g.repo, number)
	if err := g.client.DoWithContext(ctx, "PATCH", path, bytes.NewReader(raw), &resp); err != nil {
		return nil, fmt.Errorf("github UpdateIssueBody #%d: %w", number, err)
	}
	return convertGHIssue(resp), nil
}

func (g *GitHubTracker) UpdateIssueTitle(ctx context.Context, number int, title string) (*Issue, error) {
	raw, _ := json.Marshal(map[string]any{"title": title})
	var resp ghIssueResponse
	path := fmt.Sprintf("repos/%s/%s/issues/%d", g.owner, g.repo, number)
	if err := g.client.DoWithContext(ctx, "PATCH", path, bytes.NewReader(raw), &resp); err != nil {
		return nil, fmt.Errorf("github UpdateIssueTitle #%d: %w", number, err)
	}
	return convertGHIssue(resp), nil
}

func (g *GitHubTracker) ListIssues(ctx context.Context, filter IssueFilter) ([]*Issue, error) {
	var out []*Issue
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q := url.Values{}
		state := filter.State
		if state == "" {
			state = "open"
		}
		q.Set("state", state)
		q.Set("per_page", "100")
		q.Set("page", fmt.Sprint(page))
		if len(filter.Labels) > 0 {
			q.Set("labels", strings.Join(filter.Labels, ","))
		}
		path := fmt.Sprintf("repos/%s/%s/issues?%s", g.owner, g.repo, q.Encode())
		var rawList []ghIssueResponse
		if err := g.client.DoWithContext(ctx, "GET", path, nil, &rawList); err != nil {
			return nil, fmt.Errorf("github ListIssues page %d: %w", page, err)
		}
		for _, r := range rawList {
			if r.PullRequest == nil {
				out = append(out, convertGHIssue(r))
			}
		}
		if len(rawList) < 100 {
			break
		}
	}
	return out, nil
}

type ghCommentResponse struct {
	ID                int64     `json:"id"`
	Body              string    `json:"body"`
	HTMLURL           string    `json:"html_url"`
	AuthorAssociation string    `json:"author_association"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	User              struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

const maxCommentPages = 10
const maxCommentResponseBytes = 8 << 20

func (g *GitHubTracker) ListComments(ctx context.Context, issueNumber int) ([]*Comment, error) {
	return g.ListCommentsSince(ctx, issueNumber, time.Time{})
}

// ListCommentsSince bounds both the work and memory of a comment scan. Callers
// polling an outstanding request use the server timestamp of that request.
func (g *GitHubTracker) ListCommentsSince(ctx context.Context, issueNumber int, since time.Time) ([]*Comment, error) {
	var out []*Comment
	remaining := int64(maxCommentResponseBytes)
	for page := 1; page <= maxCommentPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := fmt.Sprintf("repos/%s/%s/issues/%d/comments?per_page=100&page=%d", g.owner, g.repo, issueNumber, page)
		if !since.IsZero() {
			path += "&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
		}
		resp, err := g.client.RequestWithContext(ctx, "GET", path, nil)
		if err != nil {
			return nil, fmt.Errorf("github ListComments #%d page %d: %w", issueNumber, page, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, remaining+1))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(data)) > remaining {
			return nil, fmt.Errorf("github comment scan exceeds %d bytes", maxCommentResponseBytes)
		}
		remaining -= int64(len(data))
		var rawList []ghCommentResponse
		if err := json.Unmarshal(data, &rawList); err != nil {
			return nil, fmt.Errorf("decode github comments: %w", err)
		}
		if len(rawList) > 100 {
			return nil, fmt.Errorf("github comment page exceeds 100 records")
		}
		for _, r := range rawList {
			out = append(out, &Comment{ID: r.ID, IssueNum: issueNumber, Author: r.User.Login, AuthorAssociation: r.AuthorAssociation, AuthorType: r.User.Type, Body: r.Body, HTMLURL: r.HTMLURL, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt})
		}
		if len(rawList) < 100 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("github comment scan exceeds %d pages", maxCommentPages)
}

func (g *GitHubTracker) GetComment(ctx context.Context, commentID int64) (*Comment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if commentID <= 0 {
		return nil, fmt.Errorf("invalid comment id %d", commentID)
	}
	path := fmt.Sprintf("repos/%s/%s/issues/comments/%d", g.owner, g.repo, commentID)
	var r ghCommentResponse
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &r); err != nil {
		return nil, fmt.Errorf("github GetComment %d: %w", commentID, err)
	}
	return &Comment{
		ID:                r.ID,
		Author:            r.User.Login,
		AuthorAssociation: r.AuthorAssociation,
		AuthorType:        r.User.Type,
		Body:              r.Body,
		HTMLURL:           r.HTMLURL,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}, nil
}

func (g *GitHubTracker) CreateComment(ctx context.Context, issueNumber int, body string) (*Comment, error) {
	raw, _ := json.Marshal(map[string]string{"body": body})
	path := fmt.Sprintf("repos/%s/%s/issues/%d/comments", g.owner, g.repo, issueNumber)
	var r ghCommentResponse
	if err := g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &r); err != nil {
		return nil, fmt.Errorf("github CreateComment #%d: %w", issueNumber, err)
	}
	return &Comment{
		ID:                r.ID,
		IssueNum:          issueNumber,
		Author:            r.User.Login,
		AuthorAssociation: r.AuthorAssociation,
		AuthorType:        r.User.Type,
		Body:              r.Body,
		HTMLURL:           r.HTMLURL,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}, nil
}

func (g *GitHubTracker) UpdateComment(ctx context.Context, commentID int64, body string) (*Comment, error) {
	raw, _ := json.Marshal(map[string]string{"body": body})
	path := fmt.Sprintf("repos/%s/%s/issues/comments/%d", g.owner, g.repo, commentID)
	var r ghCommentResponse
	if err := g.client.DoWithContext(ctx, "PATCH", path, bytes.NewReader(raw), &r); err != nil {
		return nil, fmt.Errorf("github UpdateComment %d: %w", commentID, err)
	}
	return &Comment{
		ID:         r.ID,
		Author:     r.User.Login,
		AuthorType: r.User.Type,
		Body:       r.Body,
		HTMLURL:    r.HTMLURL,
		CreatedAt:  r.CreatedAt,
		UpdatedAt:  r.UpdatedAt,
	}, nil
}

func (g *GitHubTracker) AddLabels(ctx context.Context, issueNumber int, labels []string) error {
	raw, _ := json.Marshal(map[string]any{"labels": labels})
	path := fmt.Sprintf("repos/%s/%s/issues/%d/labels", g.owner, g.repo, issueNumber)
	var resp any
	return g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &resp)
}

func (g *GitHubTracker) AddAssignees(ctx context.Context, issueNumber int, logins []string) error {
	raw, _ := json.Marshal(map[string]any{"assignees": logins})
	path := fmt.Sprintf("repos/%s/%s/issues/%d/assignees", g.owner, g.repo, issueNumber)
	var resp any
	return g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &resp)
}

func (g *GitHubTracker) RemoveLabel(ctx context.Context, issueNumber int, label string) error {
	path := fmt.Sprintf("repos/%s/%s/issues/%d/labels/%s", g.owner, g.repo, issueNumber, url.PathEscape(label))
	err := g.client.DoWithContext(ctx, "DELETE", path, nil, nil)
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == 404 {
		return nil // The requested projection is already absent.
	}
	return err
}

func (g *GitHubTracker) CreateDraftPR(ctx context.Context, req DraftPRRequest) (*PullRequest, error) {
	base := req.Base
	if base == "" {
		base = "main"
	}
	payload := map[string]any{
		"title": req.Title,
		"body":  req.Body,
		"head":  req.Head,
		"base":  base,
		"draft": true,
	}
	raw, _ := json.Marshal(payload)
	path := fmt.Sprintf("repos/%s/%s/pulls", g.owner, g.repo)
	var resp struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		Draft   bool   `json:"draft"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
	}
	if err := g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &resp); err != nil {
		return nil, fmt.Errorf("github CreateDraftPR: %w", err)
	}
	return &PullRequest{
		Number:  resp.Number,
		Title:   resp.Title,
		Body:    resp.Body,
		Head:    req.Head,
		Base:    base,
		State:   "open",
		Draft:   resp.Draft,
		HTMLURL: resp.HTMLURL,
	}, nil
}

func (g *GitHubTracker) UpdateDraftPR(ctx context.Context, prNumber int, title, body string) (*PullRequest, error) {
	payload := map[string]any{
		"body": body,
	}
	if strings.TrimSpace(title) != "" {
		payload["title"] = title
	}
	raw, _ := json.Marshal(payload)
	path := fmt.Sprintf("repos/%s/%s/pulls/%d", g.owner, g.repo, prNumber)
	var resp struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		Draft   bool   `json:"draft"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := g.client.DoWithContext(ctx, "PATCH", path, bytes.NewReader(raw), &resp); err != nil {
		return nil, fmt.Errorf("github UpdateDraftPR #%d: %w", prNumber, err)
	}
	return &PullRequest{
		Number:  resp.Number,
		Title:   resp.Title,
		Body:    resp.Body,
		Head:    resp.Head.Ref,
		Base:    resp.Base.Ref,
		State:   "open",
		Draft:   resp.Draft,
		HTMLURL: resp.HTMLURL,
	}, nil
}

func (g *GitHubTracker) FindDraftPR(ctx context.Context, head, base string) (*PullRequest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	qualifiedHead := head
	if !strings.Contains(head, ":") {
		qualifiedHead = g.owner + ":" + head
	}
	q := url.Values{"state": []string{"open"}, "head": []string{qualifiedHead}, "base": []string{base}, "per_page": []string{"100"}}
	path := fmt.Sprintf("repos/%s/%s/pulls?%s", g.owner, g.repo, q.Encode())
	var prs []struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		Draft   bool   `json:"draft"`
		HTMLURL string `json:"html_url"`
	}
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &prs); err != nil {
		return nil, fmt.Errorf("github FindDraftPR: %w", err)
	}
	for _, pr := range prs {
		if pr.Draft {
			return &PullRequest{Number: pr.Number, Title: pr.Title, Body: pr.Body, Head: head, Base: base, State: "open", Draft: true, HTMLURL: pr.HTMLURL}, nil
		}
	}
	return nil, nil
}

// ListPullRequests lists pull requests, most recently updated first, from the
// list endpoint alone. HeadSHA and BaseSHA come from the list response and are
// not re-resolved; use GetPullRequest before acting on a PR.
func (g *GitHubTracker) ListPullRequests(ctx context.Context, filter PullRequestFilter) ([]*PullRequest, error) {
	state := filter.State
	if state == "" {
		state = "open"
	}
	var out []*PullRequest
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q := url.Values{"state": []string{state}, "sort": []string{"updated"}, "direction": []string{"desc"}, "per_page": []string{"100"}, "page": []string{fmt.Sprint(page)}}
		path := fmt.Sprintf("repos/%s/%s/pulls?%s", g.owner, g.repo, q.Encode())
		var rawList []struct {
			Number         int        `json:"number"`
			Title          string     `json:"title"`
			Body           string     `json:"body"`
			State          string     `json:"state"`
			Draft          bool       `json:"draft"`
			HTMLURL        string     `json:"html_url"`
			CreatedAt      time.Time  `json:"created_at"`
			UpdatedAt      time.Time  `json:"updated_at"`
			MergedAt       *time.Time `json:"merged_at"`
			MergeCommitSHA string     `json:"merge_commit_sha"`
			User           struct {
				Login string `json:"login"`
			} `json:"user"`
			Head struct {
				Ref  string `json:"ref"`
				SHA  string `json:"sha"`
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
			Base struct {
				Ref  string `json:"ref"`
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"base"`
		}
		if err := g.client.DoWithContext(ctx, "GET", path, nil, &rawList); err != nil {
			return nil, fmt.Errorf("github ListPullRequests page %d: %w", page, err)
		}
		for _, r := range rawList {
			out = append(out, &PullRequest{
				Number: r.Number, Title: r.Title, Body: r.Body, State: r.State,
				Draft: r.Draft && strings.EqualFold(r.State, "open"), Merged: r.MergedAt != nil, HTMLURL: r.HTMLURL,
				Head: r.Head.Ref, HeadSHA: r.Head.SHA, HeadRepo: r.Head.Repo.FullName, Base: r.Base.Ref, BaseRepo: r.Base.Repo.FullName,
				Author: r.User.Login, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
				MergedAt: r.MergedAt, MergeCommitSHA: r.MergeCommitSHA,
			})
			if filter.Limit > 0 && len(out) == filter.Limit {
				return out, nil
			}
		}
		if len(rawList) < 100 {
			return out, nil
		}
	}
}

func (g *GitHubTracker) GetPullRequest(ctx context.Context, number int) (*PullRequest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	path := fmt.Sprintf("repos/%s/%s/pulls/%d", g.owner, g.repo, number)
	var resp struct {
		Mergeable      *bool      `json:"mergeable"`
		MergeableState string     `json:"mergeable_state"`
		Number         int        `json:"number"`
		Title          string     `json:"title"`
		Body           string     `json:"body"`
		State          string     `json:"state"`
		Merged         bool       `json:"merged"`
		MergeCommitSHA string     `json:"merge_commit_sha"`
		MergedAt       *time.Time `json:"merged_at"`
		Draft          bool       `json:"draft"`
		HTMLURL        string     `json:"html_url"`
		Head           struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if err := g.client.DoWithContext(ctx, "GET", path, nil, &resp); err != nil {
		return nil, fmt.Errorf("github GetPullRequest #%d: %w", number, err)
	}
	if strings.EqualFold(resp.State, "open") {
		if resp.Base.Ref == "" {
			return nil, fmt.Errorf("github PR #%d has no target branch", number)
		}
		// pulls/N can retain the base SHA from an earlier synchronization.
		// Resolve the branch ref itself before deciding what to rebase onto.
		var target struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		refPath := fmt.Sprintf("repos/%s/%s/git/ref/heads/%s", g.owner, g.repo, escapeRefPath(resp.Base.Ref))
		if err := g.client.DoWithContext(ctx, "GET", refPath, nil, &target); err != nil {
			return nil, fmt.Errorf("github PR #%d target branch %s: %w", number, resp.Base.Ref, err)
		}
		if target.Object.SHA == "" {
			return nil, fmt.Errorf("github PR #%d target branch has no commit", number)
		}
		resp.Base.SHA = target.Object.SHA
	}
	draft := resp.Draft
	if resp.State != "" && !strings.EqualFold(resp.State, "open") {
		draft = false
	}
	return &PullRequest{
		Mergeable: resp.Mergeable, MergeableState: resp.MergeableState,
		Number:         resp.Number,
		Title:          resp.Title,
		Body:           resp.Body,
		Head:           resp.Head.Ref,
		State:          resp.State,
		Merged:         resp.Merged,
		MergeCommitSHA: resp.MergeCommitSHA,
		MergedAt:       resp.MergedAt,
		HeadRepo:       resp.Head.Repo.FullName,
		HeadSHA:        resp.Head.SHA,
		Base:           resp.Base.Ref,
		BaseSHA:        resp.Base.SHA,
		BaseRepo:       resp.Base.Repo.FullName,
		Draft:          draft,
		HTMLURL:        resp.HTMLURL,
	}, nil
}

// GetPullRequestReviews returns review metadata, not review bodies or comments:
// untrusted PR text must never become coordinator instructions.
func (g *GitHubTracker) GetPullRequestReviews(ctx context.Context, number int) ([]PullRequestReview, error) {
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	var reviews []PullRequestReview
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews?per_page=100&page=%d", g.owner, g.repo, number, page)
		var resp []struct {
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			State       string    `json:"state"`
			CommitSHA   string    `json:"commit_id"`
			SubmittedAt time.Time `json:"submitted_at"`
		}
		if err := g.client.DoWithContext(ctx, "GET", path, nil, &resp); err != nil {
			return nil, fmt.Errorf("github GetPullRequestReviews #%d page %d: %w", number, page, err)
		}
		if len(resp) > 100 {
			return nil, fmt.Errorf("github PR review page exceeds 100 records")
		}
		for _, review := range resp {
			reviews = append(reviews, PullRequestReview{
				Author:      review.User.Login,
				State:       review.State,
				CommitSHA:   review.CommitSHA,
				SubmittedAt: review.SubmittedAt,
			})
		}
		if len(resp) < 100 {
			return reviews, nil
		}
	}
}

func (g *GitHubTracker) GetCheckStatus(ctx context.Context, ref string) ([]CheckRunResult, error) {
	runs := []CheckRunResult{}
	for page := 1; ; page++ {
		path := fmt.Sprintf("repos/%s/%s/commits/%s/check-runs?per_page=100&page=%d", g.owner, g.repo, url.PathEscape(ref), page)
		var resp struct {
			CheckRuns []struct {
				CheckRunResult
				App *struct {
					Slug string `json:"slug"`
				} `json:"app"`
			} `json:"check_runs"`
		}
		if err := g.ciJSON(ctx, path, &resp); err != nil {
			return nil, err
		}
		for _, run := range resp.CheckRuns {
			result := run.CheckRunResult
			if run.App != nil {
				result.App = run.App.Slug
			}
			runs = append(runs, result)
		}
		if len(resp.CheckRuns) < 100 {
			return runs, nil
		}
	}

}

func (g *GitHubTracker) EnsureLabels(ctx context.Context, labels []LabelSpec) error {
	for _, lb := range labels {
		raw, _ := json.Marshal(map[string]string{
			"name":        lb.Name,
			"color":       lb.Color,
			"description": lb.Description,
		})
		path := fmt.Sprintf("repos/%s/%s/labels", g.owner, g.repo)
		var resp any
		if err := g.client.DoWithContext(ctx, "POST", path, bytes.NewReader(raw), &resp); err != nil {
			// Ignore 422 already_exists
			if !strings.Contains(err.Error(), "422") && !strings.Contains(err.Error(), "already_exists") {
				return fmt.Errorf("ensure label %q: %w", lb.Name, err)
			}
		}
	}
	return nil
}

// escapeRefPath escapes each segment of a branch name so refs such as
// release/1.0 keep their slashes in REST paths.
func escapeRefPath(ref string) string {
	segments := strings.Split(ref, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

// CloseIssueCompleted uses GitHub's completed reason rather than cancellation.
func (g *GitHubTracker) CloseIssueCompleted(ctx context.Context, n int) error {
	raw, _ := json.Marshal(map[string]string{"state": "closed", "state_reason": "completed"})
	var resp ghIssueResponse
	return g.client.DoWithContext(ctx, "PATCH", fmt.Sprintf("repos/%s/%s/issues/%d", g.owner, g.repo, n), bytes.NewReader(raw), &resp)
}

func (g *GitHubTracker) RepositoryOwnerType(ctx context.Context) (string, error) {
	var metadata struct {
		Owner struct {
			Type string `json:"type"`
		} `json:"owner"`
	}
	err := g.client.DoWithContext(ctx, "GET", fmt.Sprintf("repos/%s/%s", g.owner, g.repo), nil, &metadata)
	return metadata.Owner.Type, err
}

// maxHTTPErrorBodyBytes caps error response bodies passed to go-gh's
// api.HandleHTTPError (which uses io.ReadAll) after retry exhaustion.
const maxHTTPErrorBodyBytes = 1 << 20

// githubRetryTransport shares Git's classification and wait budget. It sits
// below go-gh's headers and above the base transport, so discarded responses
// cannot reach API decoding or verbose response logging.
type githubRetryTransport struct{ base http.RoundTripper }

func (t githubRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var policy gitcredential.RetryPolicy
	current := req
	for {
		resp, err := t.base.RoundTrip(current)
		ctxErr := current.Context().Err()
		deadline, hasDeadline := current.Context().Deadline()
		// http.Client's legacy Request.Cancel timer may fire before the
		// context timer publishes Err. The absolute deadline is authoritative
		// in that interval; an explicit caller cancellation stays cancellation.
		expired := errors.Is(ctxErr, context.DeadlineExceeded) ||
			(ctxErr == nil && hasDeadline && !time.Now().Before(deadline))
		if err != nil && expired {
			// Put the deadline first so a non-timeout net.OpError cannot
			// shadow it during errors.As; retain the original cause as well.
			err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
			// The whole request budget is spent; preserve the typed cause
			// without starting another attempt or waiting for retry backoff.
			policy.Attempts++
			return resp, policy.Error(req.Context(), "GitHub REST "+req.Method, err)
		}
		observation := gitcredential.RetryObservation{Operation: req.Method, Err: err}
		if resp != nil {
			observation.Status, observation.Header = resp.StatusCode, resp.Header
			if req.Method == "GET" && resp.StatusCode == 403 && resp.Header.Get("Retry-After") == "" && resp.Header.Get("X-RateLimit-Remaining") != "0" {
				// Inspect at most 4 KiB; restore every consumed byte for final API decoding.
				prefix, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(prefix), resp.Body), resp.Body}
				if readErr == nil {
					observation.SecondaryLimit = bytes.Contains(bytes.ToLower(prefix), []byte("you have exceeded a secondary rate limit"))
				}
			}
		}
		// A body without GetBody cannot be replayed, even after a dial failure.
		replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
		if !replayable {
			policy.Attempts = 1
			if err != nil {
				return resp, policy.Error(req.Context(), "GitHub REST "+req.Method, err)
			}
			return resp, nil
		}
		again, waitErr := policy.Next(req.Context(), observation)
		if waitErr != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, policy.Error(req.Context(), "GitHub REST "+req.Method, waitErr)
		}
		if !again {
			if err != nil {
				return resp, policy.Error(req.Context(), "GitHub REST "+req.Method, err)
			}
			if policy.Exhausted() && resp != nil {
				// Decode the final response as go-gh does while bounding resp.Body so
				// a runaway or hostile error stream can never trigger an unbounded io.ReadAll.
				rawBody := resp.Body
				defer rawBody.Close()
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.LimitReader(rawBody, maxHTTPErrorBodyBytes), rawBody}
				return nil, policy.Error(req.Context(), "GitHub REST "+req.Method, api.HandleHTTPError(resp))
			}
			return resp, nil
		}
		if resp != nil {
			resp.Body.Close()
		}
		current = req.Clone(req.Context())
		if req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return nil, policy.Error(req.Context(), "GitHub REST "+req.Method, bodyErr)
			}
			current.Body = body
		}
	}
}

// ForkReader exposes only the existing fork verification GET, independently of
// the tracker used for admission and all upstream mutations.
type ForkReader struct{ tracker *GitHubTracker }

func NewForkReader(upstream, host, token string) (*ForkReader, error) {
	return newForkReader(upstream, host, token, http.DefaultTransport)
}
func newForkReader(upstream, host, token string, transport http.RoundTripper) (*ForkReader, error) {
	if token == "" {
		return nil, errors.New("empty fork read credential")
	}
	parts := strings.Split(upstream, "/")
	if len(parts) != 2 {
		return nil, errors.New("invalid upstream repository")
	}
	client, err := api.NewRESTClient(api.ClientOptions{Host: host, APIHost: forkAPIHost(host), AuthToken: token, Transport: transport, LogIgnoreEnv: true, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	if err != nil {
		return nil, errors.New("cannot initialize fork verification reader")
	}
	return &ForkReader{tracker: NewGitHubTrackerWithClient(parts[0], parts[1], client)}, nil
}
func forkAPIHost(host string) string {
	if host == "github.com" {
		return "api.github.com"
	}
	return host
}
func (r *ForkReader) VerifyForkRepository(ctx context.Context, slug, owner string, push bool) (string, error) {
	if push || !validForkSlug(slug) {
		return "", errors.New("invalid fork read request")
	}
	canonical, err := r.tracker.VerifyForkRepository(ctx, slug, owner, false)
	if err != nil {
		var status *api.HTTPError
		if errors.As(err, &status) {
			switch status.StatusCode {
			case 401:
				return "", errors.New("fork verification credential is invalid or expired")
			case 403:
				return "", errors.New("fork verification access restricted by permissions, policy, SSO or rate limits")
			case 404:
				return "", errors.New("fork repository unavailable or inaccessible")
			}
		}
		return "", errors.New("fork repository verification failed")
	}
	if !validForkSlug(canonical) || !strings.EqualFold(canonical, slug) {
		return "", errors.New("fork canonical repository mismatch")
	}
	return canonical, nil
}
func validForkSlug(slug string) bool {
	parts := strings.Split(slug, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || strings.Contains(part, "..") {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return false
			}
		}
	}
	return true
}
