package github

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const maxResponseBytes = 4 << 20

type baseClient struct {
	profile    model.AuthProfile
	store      secret.Store
	httpClient *http.Client
	baseURL    string
	parsedBase *url.URL
	tokenFn    func(context.Context) (string, error)
	scrubExtra func(string) string
}

type patClient struct {
	baseClient
	hmacKey, cachedMAC []byte
	mu                 sync.Mutex
	hasCached          bool
	cachedGen          uint64
	cachedID           model.Identity
}

// New constructs a GitHub Forge adapter for the given auth profile and secret store.
func New(profile model.AuthProfile, store secret.Store, httpClient *http.Client) (forge.Forge, error) {
	if store == nil {
		return nil, errors.New("nil secret store")
	}
	switch profile.Kind {
	case "github-pat":
		return newPATClient(profile, store, httpClient)
	case "github-app":
		return newAppClient(profile, store, httpClient)
	default:
		return nil, fmt.Errorf("unsupported github forge profile kind %q", profile.Kind)
	}
}

func newBaseClient(profile model.AuthProfile, store secret.Store, httpClient *http.Client) (baseClient, error) {
	baseURL := strings.TrimRight(cmp.Or(strings.TrimSpace(profile.BaseURL), "https://api.github.com"), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return baseClient{}, fmt.Errorf("invalid github base_url %q", baseURL)
	}
	return baseClient{
		profile:    profile,
		store:      store,
		baseURL:    baseURL,
		parsedBase: parsed,
		httpClient: cmp.Or(httpClient, &http.Client{Timeout: 30 * time.Second}),
	}, nil
}

func newPATClient(profile model.AuthProfile, store secret.Store, httpClient *http.Client) (forge.Forge, error) {
	if strings.TrimSpace(profile.TokenSecret) == "" {
		return nil, errors.New("invalid github-pat forge profile: missing token_secret")
	}
	base, err := newBaseClient(profile, store, httpClient)
	if err != nil {
		return nil, err
	}
	hmacKey := make([]byte, 32)
	if _, err := rand.Read(hmacKey); err != nil {
		return nil, fmt.Errorf("init hmac key: %w", err)
	}
	c := &patClient{baseClient: base, hmacKey: hmacKey}
	c.tokenFn = c.GitToken
	return c, nil
}

func (c *patClient) Name() string { return "github-pat" }
func (c *patClient) GitToken(ctx context.Context) (string, error) {
	tok, _, _, err := c.tokenAndMAC(ctx)
	return tok, err
}

func (c *patClient) WhoAmI(ctx context.Context) (model.Identity, error) {
	tok, gen, mac, err := c.tokenAndMAC(ctx)
	if err != nil {
		return model.Identity{}, err
	}
	c.mu.Lock()
	if c.hasCached && c.cachedGen == gen && hmac.Equal(c.cachedMAC, mac) {
		id := c.cachedID
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()
	id, err := c.fetchUser(ctx, tok)
	if err == nil {
		c.setCachedID(id, gen, mac)
	}
	return id, err
}

func (c *patClient) Health(ctx context.Context, repo string) error {
	if repo != "" {
		if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
			return err
		}
	}
	tok, gen, mac, err := c.tokenAndMAC(ctx)
	if err != nil {
		return err
	}
	id, err := c.fetchUser(ctx, tok)
	if err != nil {
		return err
	}
	c.setCachedID(id, gen, mac)
	if repo == "" {
		return nil
	}
	return c.checkRepoHealth(ctx, repo, tok)
}

func (c *patClient) setCachedID(id model.Identity, gen uint64, mac []byte) {
	c.mu.Lock()
	c.cachedID, c.cachedGen, c.cachedMAC, c.hasCached = id, gen, mac, true
	c.mu.Unlock()
}

func (c *patClient) tokenAndMAC(ctx context.Context) (string, uint64, []byte, error) {
	raw, ok := c.store.Resolve(ctx, c.profile.TokenSecret)
	if !ok || len(raw) == 0 {
		return "", 0, nil, fmt.Errorf("%w: %s", model.ErrSecretNotFound, c.profile.TokenSecret)
	}
	mac := hmac.New(sha256.New, c.hmacKey)
	mac.Write(raw)
	return string(raw), c.store.Generation(c.profile.TokenSecret), mac.Sum(nil), nil
}

func (c *patClient) fetchUser(ctx context.Context, tok string) (model.Identity, error) {
	var u struct{ Login string }
	if _, _, err := c.doJSON(ctx, http.MethodGet, c.baseURL+"/user", nil, tok, &u); err != nil {
		return model.Identity{}, err
	}
	if strings.TrimSpace(u.Login) == "" {
		return model.Identity{}, errors.New("invalid /user response: empty login")
	}
	return model.Identity{Login: u.Login}, nil
}

func (b *baseClient) checkRepoHealth(ctx context.Context, repo, tok string) error {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return err
	}
	_, _, err := b.doJSON(ctx, http.MethodGet, b.baseURL+"/repos/"+repo, nil, tok, nil)
	return err
}

func (b *baseClient) GetPR(ctx context.Context, repo string, pr int) (model.PullRequest, error) {
	if err := validateRepoPR(repo, pr); err != nil {
		return model.PullRequest{}, err
	}
	ctx = forge.WithRepo(ctx, repo)
	var raw struct {
		Number    int                          `json:"number"`
		Title     string                       `json:"title"`
		Body      string                       `json:"body"`
		Draft     bool                         `json:"draft"`
		UpdatedAt time.Time                    `json:"updated_at"`
		User      struct{ Login, Type string } `json:"user"`
		Head      struct{ SHA, Ref string }    `json:"head"`
		Base      struct{ Ref string }         `json:"base"`
		Labels    []struct{ Name string }      `json:"labels"`
		Assignees []struct{ Login string }     `json:"assignees"`
	}
	if _, _, err := b.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/pulls/%d", b.baseURL, repo, pr), nil, "", &raw); err != nil {
		return model.PullRequest{}, err
	}
	labels, assignees := make([]string, len(raw.Labels)), make([]string, len(raw.Assignees))
	for i, l := range raw.Labels {
		labels[i] = l.Name
	}
	for i, a := range raw.Assignees {
		assignees[i] = a.Login
	}
	return model.PullRequest{
		Number: raw.Number, Title: raw.Title, Body: raw.Body, Author: raw.User.Login,
		AuthorIsBot: strings.EqualFold(raw.User.Type, "Bot") || strings.HasSuffix(raw.User.Login, "[bot]"),
		IsDraft:     raw.Draft, HeadSHA: raw.Head.SHA, HeadRef: raw.Head.Ref, BaseRef: raw.Base.Ref,
		UpdatedAt: raw.UpdatedAt, Labels: labels, Assignees: assignees,
	}, nil
}

type rawPR struct {
	Number            int
	Title, Body       string
	Draft             bool      `json:"draft"`
	UpdatedAt         time.Time `json:"updated_at"`
	User              struct{ Login, Type string }
	Head, Base        struct{ SHA, Ref string }
	Labels, Assignees []struct{ Name, Login string }
}

func (r rawPR) toModel() model.PullRequest {
	p := model.PullRequest{Number: r.Number, Title: r.Title, Body: r.Body, Author: r.User.Login, AuthorIsBot: strings.EqualFold(r.User.Type, "Bot") || strings.HasSuffix(r.User.Login, "[bot]"), IsDraft: r.Draft, HeadSHA: r.Head.SHA, HeadRef: r.Head.Ref, BaseRef: r.Base.Ref, UpdatedAt: r.UpdatedAt}
	for _, l := range r.Labels {
		p.Labels = append(p.Labels, l.Name)
	}
	for _, a := range r.Assignees {
		p.Assignees = append(p.Assignees, a.Login)
	}
	return p
}

func (b *baseClient) ListOpenPRs(ctx context.Context, repo string, opts forge.ListOptions, etag string) (forge.PRListResult, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return forge.PRListResult{}, err
	}
	ctx = forge.WithRepo(ctx, repo)
	nextURL, out := fmt.Sprintf("%s/repos/%s/pulls?state=open&per_page=%d&sort=updated&direction=desc", b.baseURL, repo, cmp.Or(opts.PerPage, 100)), forge.PRListResult{}
	for page := 0; nextURL != "" && page < 100; page++ {
		var raw []rawPR
		st, hdr, err := b.doReq(ctx, http.MethodGet, nextURL, nil, "", etag, &raw)
		if err != nil {
			return forge.PRListResult{}, err
		}
		if remS := hdr.Get("X-RateLimit-Remaining"); page == 0 || remS != "" {
			lim, _ := strconv.Atoi(hdr.Get("X-RateLimit-Limit"))
			rem, _ := strconv.Atoi(remS)
			rst, _ := strconv.ParseInt(hdr.Get("X-RateLimit-Reset"), 10, 64)
			out.RateLimit = model.RateLimitInfo{CoreLimit: lim, CoreRemaining: rem, CoreResetAt: rst, Throttled: remS == "0"}
		}
		if page == 0 {
			if out.ETag, etag = cmp.Or(hdr.Get("ETag"), etag), ""; st == http.StatusNotModified {
				out.NotModified = true
				return out, nil
			}
		}
		for _, item := range raw {
			if pr := item.toModel(); opts.Assignee == "" || slices.ContainsFunc(pr.Assignees, func(a string) bool { return strings.EqualFold(a, opts.Assignee) }) {
				out.PRs = append(out.PRs, pr)
			}
		}
		nextURL = b.resolveNextLink(hdr.Get("Link"))
	}
	return out, nil
}

func (b *baseClient) OnlyBaseMergesSince(ctx context.Context, repo, base, oldSHA, newSHA string) (bool, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return false, err
	}
	ctx = forge.WithRepo(ctx, repo)
	if strings.TrimSpace(base) == "" || strings.TrimSpace(oldSHA) == "" || strings.TrimSpace(newSHA) == "" || oldSHA == newSHA {
		return false, nil
	}
	var cmpResp struct {
		Commits []struct{ Parents []struct{ SHA string } }
	}
	if _, _, err := b.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/compare/%s...%s", b.baseURL, repo, url.PathEscape(oldSHA), url.PathEscape(newSHA)), nil, "", &cmpResp); err != nil || len(cmpResp.Commits) == 0 {
		return false, err
	}
	onBase := map[string]bool{}
	for _, c := range cmpResp.Commits {
		if len(c.Parents) < 2 {
			return false, nil
		}
		for _, p := range c.Parents[1:] {
			if !onBase[p.SHA] {
				var stResp struct{ Status string }
				if _, _, err := b.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/compare/%s...%s", b.baseURL, repo, url.PathEscape(base), url.PathEscape(p.SHA)), nil, "", &stResp); err != nil || (stResp.Status != "identical" && stResp.Status != "behind") {
					return false, err
				}
				onBase[p.SHA] = true
			}
		}
	}
	return true, nil
}

func (b *baseClient) GetCommitTree(ctx context.Context, repo, sha string) (string, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return "", err
	}
	ctx = forge.WithRepo(ctx, repo)
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return "", errors.New("commit sha is empty")
	}
	var resp struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if _, _, err := b.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/git/commits/%s", b.baseURL, repo, url.PathEscape(sha)), nil, "", &resp); err != nil {
		return "", err
	}
	tree := strings.TrimSpace(resp.Tree.SHA)
	if tree == "" {
		return "", errors.New("invalid git commit response: empty tree sha")
	}
	return tree, nil
}

func (b *baseClient) CompareDiff(ctx context.Context, repo, base, head string) (string, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return "", err
	}
	ctx = forge.WithRepo(ctx, repo)
	base, head = strings.TrimSpace(base), strings.TrimSpace(head)
	if base == "" || head == "" {
		return "", errors.New("compare base or head is empty")
	}
	return b.doText(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/compare/%s...%s", b.baseURL, repo, url.PathEscape(base), url.PathEscape(head)), "application/vnd.github.v3.diff")
}

func (b *baseClient) GetCIStatus(ctx context.Context, repo, headSHA string) (model.CIStatus, error) {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return model.CIStatus{}, err
	}
	ctx = forge.WithRepo(ctx, repo)
	if strings.TrimSpace(headSHA) == "" {
		return model.CIStatus{}, errors.New("headSHA is empty")
	}
	var out model.CIStatus
	var readable int
	var pending, failed bool
	for _, ep := range []struct{ name, path string }{
		{"actions/runs", fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s", repo, url.QueryEscape(headSHA))},
		{"check-runs", fmt.Sprintf("/repos/%s/commits/%s/check-runs", repo, url.PathEscape(headSHA))},
	} {
		var resp struct {
			WorkflowRuns []model.CICheckItem `json:"workflow_runs"`
			CheckRuns    []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				App        struct {
					Slug string `json:"slug"`
				} `json:"app"`
			} `json:"check_runs"`
		}
		if st, _, err := b.doJSON(ctx, http.MethodGet, b.baseURL+ep.path, nil, "", &resp); st == http.StatusForbidden {
			out.Unreadable = append(out.Unreadable, ep.name)
			continue
		} else if err != nil {
			return model.CIStatus{}, err
		}
		readable++
		for _, item := range resp.WorkflowRuns {
			item.Kind = "workflow_run"
			out.Items = append(out.Items, item)
			pending = pending || item.Status != "completed"
			failed = failed || (item.Status == "completed" && isFailedConclusion(item.Conclusion))
		}
		for _, cr := range resp.CheckRuns {
			item := model.CICheckItem{
				Name:       cr.Name,
				Status:     cr.Status,
				Conclusion: cr.Conclusion,
				Kind:       "check_run",
				AppSlug:    cr.App.Slug,
			}
			out.Items = append(out.Items, item)
			pending = pending || item.Status != "completed"
			failed = failed || (item.Status == "completed" && isFailedConclusion(item.Conclusion))
		}
	}
	var cs struct {
		State    string                            `json:"state"`
		Statuses []struct{ Context, State string } `json:"statuses"`
	}
	if st, _, err := b.doJSON(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/commits/%s/status", b.baseURL, repo, url.PathEscape(headSHA)), nil, "", &cs); st == http.StatusForbidden {
		out.Unreadable = append(out.Unreadable, "commit-status")
	} else if err != nil {
		return model.CIStatus{}, err
	} else {
		readable++
		for _, s := range cs.Statuses {
			out.Items = append(out.Items, model.CICheckItem{Name: s.Context, Status: s.State, Conclusion: s.State, Kind: "commit_status"})
			pending, failed = pending || s.State == "pending", failed || s.State == "failure" || s.State == "error"
		}
		pending = pending || (len(cs.Statuses) > 0 && cs.State == "pending")
		failed = failed || cs.State == "failure" || cs.State == "error"
	}
	out.State = model.CISettled
	if readable == 0 {
		out.State = model.CIUnknown
	} else if pending {
		out.State = model.CIPending
	} else if failed {
		out.State = model.CIFailed
	}
	return out, nil
}

func (b *baseClient) ListReviews(ctx context.Context, repo string, pr int) ([]model.Review, error) {
	if err := validateRepoPR(repo, pr); err != nil {
		return nil, err
	}
	ctx = forge.WithRepo(ctx, repo)
	nextURL := fmt.Sprintf("%s/repos/%s/pulls/%d/reviews?per_page=100", b.baseURL, repo, pr)
	var out []model.Review
	for page := 0; nextURL != "" && page < 100; page++ {
		var raw []struct {
			ID          int64                  `json:"id"`
			User        struct{ Login string } `json:"user"`
			CommitID    string                 `json:"commit_id"`
			State       string                 `json:"state"`
			Body        string                 `json:"body"`
			SubmittedAt time.Time              `json:"submitted_at"`
		}
		_, hdr, err := b.doJSON(ctx, http.MethodGet, nextURL, nil, "", &raw)
		if err != nil {
			return nil, err
		}
		for _, r := range raw {
			out = append(out, model.Review{ID: r.ID, Author: r.User.Login, CommitID: r.CommitID, State: r.State, Body: r.Body, SubmittedAt: r.SubmittedAt})
		}
		nextURL = b.resolveNextLink(hdr.Get("Link"))
	}
	return out, nil
}

func (b *baseClient) ListReviewComments(ctx context.Context, repo string, pr int) ([]model.Comment, error) {
	return b.listComments(ctx, repo, pr, "pulls")
}

func (b *baseClient) ListIssueComments(ctx context.Context, repo string, pr int) ([]model.Comment, error) {
	return b.listComments(ctx, repo, pr, "issues")
}

func (b *baseClient) listComments(ctx context.Context, repo string, pr int, resource string) ([]model.Comment, error) {
	if err := validateRepoPR(repo, pr); err != nil {
		return nil, err
	}
	ctx = forge.WithRepo(ctx, repo)
	nextURL := fmt.Sprintf("%s/repos/%s/%s/%d/comments?per_page=100", b.baseURL, repo, resource, pr)
	var out []model.Comment
	for page := 0; nextURL != "" && page < 100; page++ {
		var raw []struct {
			ID                int64                  `json:"id"`
			User              struct{ Login string } `json:"user"`
			Path              string                 `json:"path"`
			Line              int                    `json:"line"`
			OriginalLine      int                    `json:"original_line"`
			InReplyToID       int64                  `json:"in_reply_to_id"`
			AuthorAssociation string                 `json:"author_association"`
			Body              string                 `json:"body"`
			CreatedAt         time.Time              `json:"created_at"`
		}
		_, hdr, err := b.doJSON(ctx, http.MethodGet, nextURL, nil, "", &raw)
		if err != nil {
			return nil, err
		}
		for _, c := range raw {
			out = append(out, model.Comment{
				ID:                c.ID,
				Author:            c.User.Login,
				Path:              c.Path,
				Line:              cmp.Or(c.Line, c.OriginalLine),
				InReplyToID:       c.InReplyToID,
				AuthorAssociation: c.AuthorAssociation,
				Body:              c.Body,
				CreatedAt:         c.CreatedAt,
			})
		}
		nextURL = b.resolveNextLink(hdr.Get("Link"))
	}
	return out, nil
}

func (b *baseClient) AddCommentReaction(ctx context.Context, repo string, commentID int64, reaction string, isReviewComment bool) error {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return err
	}
	if commentID <= 0 {
		return fmt.Errorf("invalid comment ID %d", commentID)
	}
	reaction = strings.TrimSpace(reaction)
	if reaction == "" {
		return errors.New("reaction is empty")
	}
	resource := "issues"
	if isReviewComment {
		resource = "pulls"
	}
	payload, err := json.Marshal(struct {
		Content string `json:"content"`
	}{Content: reaction})
	if err != nil {
		return err
	}
	ctx = forge.WithRepo(ctx, repo)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/comments/%d/reactions", b.baseURL, repo, resource, commentID)
	_, _, err = b.doJSON(ctx, http.MethodPost, endpoint, bytes.NewReader(payload), "", nil)
	return err
}

func (b *baseClient) doText(ctx context.Context, method, rawURL, accept string) (string, error) {
	tok, err := b.tokenFn(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return "", b.scrubErr(err, tok)
	}
	if req.URL.Scheme == b.parsedBase.Scheme && req.URL.Host == b.parsedBase.Host {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "pr-auto-review/2.0")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return "", b.scrubErr(err, tok)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", b.scrubErr(err, tok)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var msg struct{ Message string }
		_ = json.Unmarshal(body, &msg)
		return "", b.scrubErr(fmt.Errorf("github %s %s: HTTP %d %s", method, req.URL.Path, resp.StatusCode, msg.Message), tok)
	}
	if len(body) > maxResponseBytes {
		return "", b.scrubErr(fmt.Errorf("github %s %s: response exceeds %d bytes", method, req.URL.Path, maxResponseBytes), tok)
	}
	return string(body), nil
}

func (b *baseClient) doJSON(ctx context.Context, method, rawURL string, reqBody io.Reader, tok string, dst any) (int, http.Header, error) {
	return b.doReq(ctx, method, rawURL, reqBody, tok, "", dst)
}

func (b *baseClient) doReq(ctx context.Context, method, rawURL string, reqBody io.Reader, tok, etag string, dst any) (int, http.Header, error) {
	if tok == "" {
		var err error
		if tok, err = b.tokenFn(ctx); err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reqBody)
	if err != nil {
		return 0, nil, b.scrubErr(err, tok)
	}
	if req.URL.Scheme == b.parsedBase.Scheme && req.URL.Host == b.parsedBase.Host {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "pr-auto-review/2.0")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return 0, nil, b.scrubErr(err, tok)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && etag != "" {
		return resp.StatusCode, resp.Header, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, resp.Header, b.scrubErr(err, tok)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var msg struct{ Message string }
		_ = json.Unmarshal(body, &msg)
		return resp.StatusCode, resp.Header, b.scrubErr(fmt.Errorf("github %s %s: HTTP %d %s", method, req.URL.Path, resp.StatusCode, msg.Message), tok)
	}
	if dst != nil {
		if err := json.Unmarshal(body, dst); err != nil {
			return resp.StatusCode, resp.Header, b.scrubErr(fmt.Errorf("decode %s: %w", req.URL.Path, err), tok)
		}
	}
	return resp.StatusCode, resp.Header, nil
}

func (b *baseClient) resolveNextLink(link string) string {
	for _, part := range strings.Split(link, ",") {
		segs := strings.Split(strings.TrimSpace(part), ";")
		t := strings.TrimSpace(segs[0])
		if len(segs) < 2 || len(t) < 3 || t[0] != '<' || t[len(t)-1] != '>' {
			continue
		}
		for _, p := range segs[1:] {
			if p = strings.TrimSpace(p); p == `rel="next"` || p == "rel=next" {
				if u, err := b.parsedBase.Parse(t[1 : len(t)-1]); err == nil && u.Scheme == b.parsedBase.Scheme && u.Host == b.parsedBase.Host {
					return u.String()
				}
				return ""
			}
		}
	}
	return ""
}

func (b *baseClient) scrubErr(err error, extraSecrets ...string) error {
	msg := err.Error()
	if sc := b.store.Scrubber(); sc != nil {
		msg = sc.Scrub(msg)
	}
	for _, sec := range extraSecrets {
		if sec != "" {
			msg = strings.ReplaceAll(msg, sec, "[REDACTED]")
		}
	}
	if b.scrubExtra != nil {
		msg = b.scrubExtra(msg)
	}
	return errors.New(msg)
}

func (c *patClient) PublishCheckRun(_ context.Context, _ string, _ forge.CheckRunRequest) error {
	return errors.New("github-pat cannot publish check runs; github-app required")
}

func (c *patClient) SubmitReview(ctx context.Context, repo string, pr int, req forge.SubmitReviewRequest) (forge.SubmitReviewResult, error) {
	if err := validateRepoPR(repo, pr); err != nil {
		return forge.SubmitReviewResult{}, err
	}
	event := reviewEvent(req.Verdict)
	if c.profile.CommentOnly {
		event = "COMMENT"
	} else if event != "COMMENT" && req.PRAuthor != "" {
		id, err := c.WhoAmI(ctx)
		if err != nil {
			return forge.SubmitReviewResult{}, err
		}
		if strings.EqualFold(req.PRAuthor, id.Login) {
			event = "COMMENT"
		}
	}
	return c.submitReview(ctx, repo, pr, event, req)
}

func reviewEvent(v model.Verdict) string {
	switch v.Kind {
	case model.VerdictClean:
		return "APPROVE"
	case model.VerdictFindings:
		if v.NonBlocking {
			return "COMMENT"
		}
		return "REQUEST_CHANGES"
	default:
		return "COMMENT"
	}
}

type reviewSubmitPayload struct {
	CommitID string                `json:"commit_id"`
	Body     string                `json:"body"`
	Event    string                `json:"event"`
	Comments []model.InlineComment `json:"comments,omitempty"`
}

func (b *baseClient) submitReview(ctx context.Context, repo string, pr int, event string, req forge.SubmitReviewRequest) (forge.SubmitReviewResult, error) {
	ctx = forge.WithRepo(ctx, repo)
	tok, err := b.tokenFn(ctx)
	if err != nil {
		return forge.SubmitReviewResult{}, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d/reviews", b.baseURL, repo, pr)
	payload, err := json.Marshal(reviewSubmitPayload{
		CommitID: req.CommitID,
		Body:     req.Body,
		Event:    event,
		Comments: req.Comments,
	})
	if err != nil {
		return forge.SubmitReviewResult{}, err
	}
	st, hdr, err := b.doJSON(ctx, http.MethodPost, endpoint, bytes.NewReader(payload), tok, nil)
	if err == nil {
		return forge.SubmitReviewResult{EventPosted: event, HTTPStatus: st, InlineCount: len(req.Comments)}, nil
	}
	subErr := b.classifySubmitError(ctx, repo, pr, req.CommitID, st, hdr, err)
	var se *forge.SubmitError
	if st == http.StatusUnprocessableEntity && len(req.Comments) > 0 && (!errors.As(subErr, &se) || se.Kind != "stale_head") {
		fbPayload, mErr := json.Marshal(reviewSubmitPayload{
			CommitID: req.CommitID,
			Body:     cmp.Or(req.FallbackBody, req.Body),
			Event:    event,
		})
		if mErr != nil {
			return forge.SubmitReviewResult{}, mErr
		}
		fbSt, fbHdr, fbErr := b.doJSON(ctx, http.MethodPost, endpoint, bytes.NewReader(fbPayload), tok, nil)
		if fbErr == nil {
			return forge.SubmitReviewResult{
				EventPosted: event, HTTPStatus: fbSt, InlineCount: 0, FallbackUsed: true,
			}, nil
		}
		return forge.SubmitReviewResult{}, b.classifySubmitError(ctx, repo, pr, req.CommitID, fbSt, fbHdr, fbErr)
	}
	return forge.SubmitReviewResult{}, subErr
}

func (b *baseClient) classifySubmitError(ctx context.Context, repo string, pr int, commitID string, st int, hdr http.Header, err error) error {
	msg := err.Error()
	switch {
	case st == 0:
		return &forge.SubmitError{Kind: "github_transient", HTTPStatus: 0, Retryable: true, Message: msg}
	case st == http.StatusUnprocessableEntity:
		kind := "github_rejected"
		if commitID != "" {
			if cur, gErr := b.GetPR(ctx, repo, pr); gErr == nil && cur.HeadSHA != "" && cur.HeadSHA != commitID {
				kind = "stale_head"
			}
		}
		return &forge.SubmitError{Kind: kind, HTTPStatus: st, Retryable: false, Message: msg}
	case st == http.StatusTooManyRequests || (st == http.StatusForbidden && isRateLimitResponse(hdr, msg)):
		return &forge.SubmitError{Kind: "github_transient", HTTPStatus: st, Retryable: true, Message: msg, Err: model.ErrRateLimited}
	case st >= 500:
		return &forge.SubmitError{Kind: "github_transient", HTTPStatus: st, Retryable: true, Message: msg}
	default:
		return &forge.SubmitError{Kind: "github_rejected", HTTPStatus: st, Retryable: false, Message: msg}
	}
}

func isRateLimitResponse(hdr http.Header, msg string) bool {
	return hdr.Get("Retry-After") != "" ||
		hdr.Get("X-RateLimit-Remaining") == "0" ||
		strings.Contains(strings.ToLower(msg), "rate limit")
}

func isFailedConclusion(c string) bool {
	return c == "failure" || c == "timed_out" || c == "cancelled" || c == "action_required" || c == "startup_failure"
}

func validateRepoPR(repo string, pr int) error {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return err
	}
	if pr <= 0 {
		return fmt.Errorf("invalid PR number %d", pr)
	}
	return nil
}
