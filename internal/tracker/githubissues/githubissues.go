package githubissues

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
)

const (
	maxFetchedIssues = 3
	maxResponseBytes = 4 << 20
)

var (
	closingRefRE     = regexp.MustCompile(`(?i)\b(?:closes|close|closed|fixes|fix|fixed|resolves|resolve|resolved)\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([0-9]+)|#([0-9]+)|https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/([0-9]+))\b`)
	relatedKeywordRE = regexp.MustCompile(`(?i)\b(?:part\s+of|refs|ref)\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([0-9]+)|#([0-9]+)|https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/([0-9]+))\b`)
	issueURLRE       = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/([0-9]+)\b`)
	headLeadingRE    = regexp.MustCompile(`(?i)(?:^|/)([0-9]+)-`)
	headKeywordRE    = regexp.MustCompile(`(?i)(?:^|[-/_])(?:issue|gh)-?([0-9]+)\b`)
	headHashRE       = regexp.MustCompile(`#([0-9]+)\b`)
	headingRE        = regexp.MustCompile(`^\s*#{1,6}\s+`)
	acceptHeadingRE  = regexp.MustCompile(`(?i)^\s*(?:#{1,6}\s*|\*\*\s*)?acceptance(?:\s+criteria)?\b`)
	listItemRE       = regexp.MustCompile(`^\s*(?:[-*+]\s+(?:\[[ xX]\]\s+)?|[0-9]+\.\s+)(.+)$`)
	taskCheckRE      = regexp.MustCompile(`^\s*[-*+]\s+\[[ xX]\]\s+(.+)$`)
)

// Client implements tracker.Tracker against GitHub Issues and GraphQL.
type Client struct {
	profile    model.AuthProfile
	forge      forge.Forge
	store      secret.Store
	httpClient *http.Client
	baseURL    string
	parsedBase *url.URL
}

type issueData struct {
	Number int
	Title  string
	State  string
	Body   string
}

type refCandidate struct {
	key       string
	repo      string
	number    int
	kind      string
	preloaded *issueData
}

// New constructs a GitHub Issues tracker reusing github.New for PAT/App authentication.
func New(profile model.AuthProfile, store secret.Store, httpClient *http.Client) (tracker.Tracker, error) {
	fg, err := github.New(profile, store, httpClient)
	if err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(cmp.Or(strings.TrimSpace(profile.BaseURL), "https://api.github.com"), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid github base_url %q", baseURL)
	}
	return &Client{
		profile:    profile,
		forge:      fg,
		store:      store,
		httpClient: cmp.Or(httpClient, &http.Client{Timeout: 30 * time.Second}),
		baseURL:    baseURL,
		parsedBase: parsed,
	}, nil
}

func (c *Client) Name() string { return "github-issues" }

func (c *Client) Health(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.forge.Health(ctx, ""); err != nil {
		return c.scrubErr(err, "")
	}
	if c.profile.Kind == "github-app" && c.profile.InstallationID == 0 && forge.RepoFromContext(ctx) == "" {
		return nil
	}
	tok, err := c.forge.GitToken(ctx)
	if err != nil {
		return c.scrubErr(err, "")
	}
	var resp struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.doGraphQL(ctx, tok, `query { viewer { login } }`, nil, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		return c.scrubErr(errors.New(resp.Errors[0].Message), tok)
	}
	return nil
}

func (c *Client) ResolveIssues(ctx context.Context, req tracker.TrackerRequest) (tracker.TaskBriefing, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	owner, name, err := gitops.ValidateRepoSlug(req.Repo)
	if err != nil {
		return tracker.TaskBriefing{}, err
	}
	ctx = forge.WithRepo(ctx, req.Repo)

	var candidates []*refCandidate
	byKey := map[string]int{}
	add := func(refRepo string, num int, kind string, pre *issueData) {
		if num <= 0 {
			return
		}
		targetRepo := cmp.Or(refRepo, req.Repo)
		if _, _, err := gitops.ValidateRepoSlug(targetRepo); err != nil {
			return
		}
		key := fmt.Sprintf("%s#%d", targetRepo, num)
		if strings.EqualFold(targetRepo, req.Repo) {
			key = fmt.Sprintf("#%d", num)
		}
		norm := strings.ToLower(key)
		if idx, exists := byKey[norm]; exists {
			if kind == "closing" && candidates[idx].kind != "closing" {
				candidates[idx].kind = "closing"
			}
			if pre != nil && candidates[idx].preloaded == nil {
				candidates[idx].preloaded = pre
			}
			return
		}
		byKey[norm] = len(candidates)
		candidates = append(candidates, &refCandidate{
			key: key, repo: targetRepo, number: num, kind: kind, preloaded: pre,
		})
	}

	extractBodyRefs(req.Body, closingRefRE, "closing", add)
	if req.PR > 0 {
		if tok, tokErr := c.forge.GitToken(ctx); tokErr == nil && tok != "" {
			for _, gNode := range c.fetchClosingGraphQL(ctx, tok, owner, name, req.PR) {
				add(gNode.repo, gNode.issue.Number, "closing", &gNode.issue)
			}
		}
	}
	for _, rx := range []*regexp.Regexp{headLeadingRE, headKeywordRE, headHashRE} {
		for _, m := range rx.FindAllStringSubmatch(req.HeadRef, -1) {
			if num, err := strconv.Atoi(m[1]); err == nil {
				add("", num, "related", nil)
			}
		}
	}
	extractBodyRefs(req.Body, relatedKeywordRE, "related", add)
	for _, m := range issueURLRE.FindAllStringSubmatch(req.Body, -1) {
		if num, err := strconv.Atoi(m[2]); err == nil {
			add(m[1], num, "related", nil)
		}
	}

	ordered := make([]*refCandidate, 0, len(candidates))
	for _, cand := range candidates {
		if cand.kind == "closing" {
			ordered = append(ordered, cand)
		}
	}
	for _, cand := range candidates {
		if cand.kind != "closing" {
			ordered = append(ordered, cand)
		}
	}

	var out tracker.TaskBriefing
	var sections []string
	for i, cand := range ordered {
		if out.Fetched >= maxFetchedIssues {
			for _, rem := range ordered[i:] {
				out.Additional = append(out.Additional, rem.key)
			}
			break
		}
		data := cand.preloaded
		if data == nil || strings.TrimSpace(data.Title) == "" {
			fetched, ok := c.fetchIssue(ctx, cand.repo, cand.number)
			if !ok {
				out.Unreadable = append(out.Unreadable, cand.key)
				continue
			}
			data = &fetched
		}
		out.Fetched++
		sections = append(sections, renderIssue(cand.key, cand.kind, *data))
	}
	if len(out.Unreadable) > 0 {
		sections = append(sections, "Unreadable issues: "+strings.Join(out.Unreadable, ", "))
	}
	if len(out.Additional) > 0 {
		sections = append(sections, "Additional issues: "+strings.Join(out.Additional, ", "))
	}
	out.Markdown = strings.Join(sections, "\n\n")
	return out, nil
}

func extractBodyRefs(body string, rx *regexp.Regexp, kind string, add func(string, int, string, *issueData)) {
	for _, m := range rx.FindAllStringSubmatch(body, -1) {
		var repo, numStr string
		switch {
		case m[1] != "":
			repo, numStr = m[1], m[2]
		case m[3] != "":
			numStr = m[3]
		default:
			repo, numStr = m[4], m[5]
		}
		if num, err := strconv.Atoi(numStr); err == nil {
			add(repo, num, kind, nil)
		}
	}
}

type gqlClosingNode struct {
	repo  string
	issue issueData
}

func (c *Client) fetchClosingGraphQL(ctx context.Context, tok, owner, repo string, pr int) []gqlClosingNode {
	const query = `query($owner: String!, $repo: String!, $pr: Int!) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $pr) {
      closingIssuesReferences(first: 10) {
        nodes {
          number
          title
          body
          state
          url
          repository { nameWithOwner }
        }
      }
    }
  }
}`
	var resp struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ClosingIssuesReferences struct {
						Nodes []struct {
							Number     int    `json:"number"`
							Title      string `json:"title"`
							Body       string `json:"body"`
							State      string `json:"state"`
							Repository struct {
								NameWithOwner string `json:"nameWithOwner"`
							} `json:"repository"`
						} `json:"nodes"`
					} `json:"closingIssuesReferences"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	vars := map[string]any{"owner": owner, "repo": repo, "pr": pr}
	if _, err := c.doGraphQL(ctx, tok, query, vars, &resp); err != nil {
		return nil
	}
	nodes := resp.Data.Repository.PullRequest.ClosingIssuesReferences.Nodes
	out := make([]gqlClosingNode, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, gqlClosingNode{
			repo:  n.Repository.NameWithOwner,
			issue: issueData{Number: n.Number, Title: n.Title, State: strings.ToLower(n.State), Body: n.Body},
		})
	}
	return out
}

func (c *Client) fetchIssue(ctx context.Context, repo string, num int) (issueData, bool) {
	tok, err := c.forge.GitToken(forge.WithRepo(ctx, repo))
	if err != nil {
		return issueData{}, false
	}
	var raw struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
	}
	endpoint := fmt.Sprintf("%s/repos/%s/issues/%d", c.baseURL, repo, num)
	if _, err := c.doRequest(ctx, http.MethodGet, endpoint, nil, tok, &raw); err != nil {
		return issueData{}, false
	}
	return issueData{Number: raw.Number, Title: raw.Title, State: strings.ToLower(raw.State), Body: raw.Body}, true
}

func (c *Client) doGraphQL(ctx context.Context, tok, query string, vars map[string]any, dst any) (int, error) {
	payload, err := json.Marshal(struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables,omitempty"`
	}{Query: query, Variables: vars})
	if err != nil {
		return 0, c.scrubErr(err, tok)
	}
	return c.doRequest(ctx, http.MethodPost, c.baseURL+"/graphql", bytes.NewReader(payload), tok, dst)
}

func (c *Client) doRequest(ctx context.Context, method, rawURL string, body io.Reader, tok string, dst any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, c.scrubErr(err, tok)
	}
	if req.URL.Scheme == c.parsedBase.Scheme && req.URL.Host == c.parsedBase.Host && tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "pr-auto-review/2.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, c.scrubErr(err, tok)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, c.scrubErr(err, tok)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var msg struct{ Message string }
		_ = json.Unmarshal(raw, &msg)
		return resp.StatusCode, c.scrubErr(fmt.Errorf("github %s %s: HTTP %d %s", method, req.URL.Path, resp.StatusCode, msg.Message), tok)
	}
	if dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.StatusCode, c.scrubErr(fmt.Errorf("decode %s: %w", req.URL.Path, err), tok)
		}
	}
	return resp.StatusCode, nil
}

func (c *Client) scrubErr(err error, tok string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if sc := c.store.Scrubber(); sc != nil {
		msg = sc.Scrub(msg)
	}
	if tok != "" {
		msg = strings.ReplaceAll(msg, tok, "[REDACTED]")
	}
	if errors.Is(err, model.ErrSecretNotFound) {
		return fmt.Errorf("%w: %s", model.ErrSecretNotFound, msg)
	}
	return errors.New(msg)
}

func renderIssue(key, kind string, issue issueData) string {
	state := cmp.Or(issue.State, "unknown")
	header := fmt.Sprintf("### %s: %s (%s, %s)", key, strings.TrimSpace(issue.Title), kind, state)
	if kind == "closing" {
		body := strings.TrimSpace(issue.Body)
		if body == "" {
			return header
		}
		return header + "\n" + body
	}
	items := extractAcceptanceList(issue.Body)
	if len(items) == 0 {
		return header
	}
	return header + "\n" + strings.Join(items, "\n")
}

func extractAcceptanceList(body string) []string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	var items, fallback []string
	inSection := false
	for _, line := range lines {
		if acceptHeadingRE.MatchString(line) {
			inSection = true
			continue
		}
		if headingRE.MatchString(line) {
			inSection = false
			continue
		}
		trimmed := strings.TrimSpace(line)
		if inSection {
			if listItemRE.MatchString(line) {
				items = append(items, trimmed)
			}
			continue
		}
		if taskCheckRE.MatchString(line) {
			fallback = append(fallback, trimmed)
		}
	}
	if len(items) > 0 {
		return items
	}
	return fallback
}
