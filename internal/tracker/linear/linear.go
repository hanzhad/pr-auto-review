package linear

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
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/tracker"
)

const (
	defaultEndpoint  = "https://api.linear.app/graphql"
	maxFetchedIssues = 3
	maxResponseBytes = 4 << 20
)

var issueKeyRE = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,9}-\d+)\b`)

// Client implements tracker.Tracker against Linear's GraphQL API.
type Client struct {
	profile    model.AuthProfile
	store      secret.Store
	httpClient *http.Client
	endpoint   string
}

type issueData struct {
	Identifier  string
	Title       string
	State       string
	Description string
	URL         string
	Labels      []string
}

// New constructs a Linear GraphQL tracker adapter.
func New(profile model.AuthProfile, store secret.Store, httpClient *http.Client) (tracker.Tracker, error) {
	if store == nil {
		return nil, errors.New("nil secret store")
	}
	if profile.Kind != "linear" {
		return nil, fmt.Errorf("unsupported linear tracker profile kind %q", profile.Kind)
	}
	if strings.TrimSpace(profile.TokenSecret) == "" {
		return nil, errors.New("invalid linear tracker profile: missing token_secret")
	}
	endpoint := cmp.Or(strings.TrimSpace(profile.Endpoint), defaultEndpoint)
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid linear endpoint %q", endpoint)
	}
	return &Client{
		profile:    profile,
		store:      store,
		httpClient: cmp.Or(httpClient, &http.Client{Timeout: 30 * time.Second}),
		endpoint:   endpoint,
	}, nil
}

func (c *Client) Name() string { return "linear" }

func (c *Client) Health(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	tok, err := c.resolveToken(ctx)
	if err != nil {
		return err
	}
	var resp struct {
		Data struct {
			Viewer struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"viewer"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.doGraphQL(ctx, tok, `query { viewer { id name } }`, nil, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		return c.scrubErr(errors.New(resp.Errors[0].Message), tok)
	}
	if strings.TrimSpace(resp.Data.Viewer.ID) == "" {
		return errors.New("linear viewer query returned empty viewer")
	}
	return nil
}

func (c *Client) ResolveIssues(ctx context.Context, req tracker.TrackerRequest) (tracker.TaskBriefing, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	keys := extractIssueKeys(req.Title, req.Body, req.HeadRef)
	if len(keys) == 0 {
		return tracker.TaskBriefing{}, nil
	}
	tok, err := c.resolveToken(ctx)
	if err != nil {
		return tracker.TaskBriefing{}, err
	}

	var out tracker.TaskBriefing
	var sections []string
	for i, key := range keys {
		if i >= maxFetchedIssues {
			out.Additional = append(out.Additional, keys[i:]...)
			break
		}
		issue, ok := c.fetchIssue(ctx, tok, key)
		if !ok {
			out.Unreadable = append(out.Unreadable, key)
			continue
		}
		out.Fetched++
		sections = append(sections, renderIssue(key, issue))
	}
	if len(out.Unreadable) > 0 {
		sections = append(sections, "Unreadable issues: "+strings.Join(out.Unreadable, ", "))
	}
	if len(out.Additional) > 0 {
		sections = append(sections, "Additional issues: "+strings.Join(out.Additional, ", "))
	}
	out.Markdown = c.scrubText(strings.Join(sections, "\n\n"), tok)
	return out, nil
}

func extractIssueKeys(inputs ...string) []string {
	var keys []string
	seen := make(map[string]struct{})
	for _, input := range inputs {
		for _, m := range issueKeyRE.FindAllStringSubmatch(input, -1) {
			key := m[1]
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}

func (c *Client) resolveToken(ctx context.Context) (string, error) {
	raw, ok := c.store.Resolve(ctx, c.profile.TokenSecret)
	if !ok || len(raw) == 0 {
		return "", fmt.Errorf("%w: %s", model.ErrSecretNotFound, c.profile.TokenSecret)
	}
	return string(raw), nil
}

func (c *Client) fetchIssue(ctx context.Context, tok, key string) (issueData, bool) {
	const query = `query($identifier: String!) {
  issue(id: $identifier) {
    id
    identifier
    title
    description
    url
    state { name }
    labels { nodes { name } }
  }
}`
	var resp struct {
		Data struct {
			Issue *struct {
				ID          string `json:"id"`
				Identifier  string `json:"identifier"`
				Title       string `json:"title"`
				Description string `json:"description"`
				URL         string `json:"url"`
				State       struct {
					Name string `json:"name"`
				} `json:"state"`
				Labels struct {
					Nodes []struct {
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
			} `json:"issue"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	vars := map[string]any{"identifier": key}
	if err := c.doGraphQL(ctx, tok, query, vars, &resp); err != nil || len(resp.Errors) > 0 || resp.Data.Issue == nil {
		return issueData{}, false
	}
	raw := resp.Data.Issue
	labels := make([]string, 0, len(raw.Labels.Nodes))
	for _, n := range raw.Labels.Nodes {
		if name := strings.TrimSpace(n.Name); name != "" {
			labels = append(labels, name)
		}
	}
	return issueData{
		Identifier:  cmp.Or(strings.TrimSpace(raw.Identifier), key),
		Title:       raw.Title,
		State:       raw.State.Name,
		Description: raw.Description,
		URL:         raw.URL,
		Labels:      labels,
	}, true
}

func (c *Client) doGraphQL(ctx context.Context, tok, query string, vars map[string]any, dst any) error {
	payload, err := json.Marshal(struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables,omitempty"`
	}{Query: query, Variables: vars})
	if err != nil {
		return c.scrubErr(err, tok)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return c.scrubErr(err, tok)
	}
	authHeader := tok
	if c.profile.OAuth || strings.HasPrefix(tok, "lin_"+"oauth_") {
		authHeader = "Bearer " + tok
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pr-auto-review/2.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return c.scrubErr(err, tok)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return c.scrubErr(err, tok)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(raw, &errResp)
		msg := ""
		if len(errResp.Errors) > 0 {
			msg = errResp.Errors[0].Message
		}
		return c.scrubErr(fmt.Errorf("linear POST %s: HTTP %d %s", req.URL.Path, resp.StatusCode, msg), tok)
	}
	if dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			return c.scrubErr(fmt.Errorf("decode %s: %w", req.URL.Path, err), tok)
		}
	}
	return nil
}

func (c *Client) scrubText(text, tok string) string {
	if sc := c.store.Scrubber(); sc != nil {
		text = sc.Scrub(text)
	}
	if tok != "" {
		text = strings.ReplaceAll(text, tok, "[REDACTED]")
	}
	return text
}

func (c *Client) scrubErr(err error, tok string) error {
	if err == nil {
		return nil
	}
	msg := c.scrubText(err.Error(), tok)
	if errors.Is(err, model.ErrSecretNotFound) {
		return fmt.Errorf("%w: %s", model.ErrSecretNotFound, msg)
	}
	return errors.New(msg)
}

func renderIssue(key string, issue issueData) string {
	state := cmp.Or(strings.TrimSpace(issue.State), "unknown")
	header := fmt.Sprintf("### %s: %s (%s)", cmp.Or(issue.Identifier, key), strings.TrimSpace(issue.Title), state)
	var lines []string
	lines = append(lines, header)
	if len(issue.Labels) > 0 {
		lines = append(lines, "Labels: "+strings.Join(issue.Labels, ", "))
	}
	if u := strings.TrimSpace(issue.URL); u != "" {
		lines = append(lines, "URL: "+u)
	}
	if desc := strings.TrimSpace(issue.Description); desc != "" {
		lines = append(lines, "", desc)
	}
	return strings.Join(lines, "\n")
}
