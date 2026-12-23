package github

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const (
	jwtSkewOffset        = 60 * time.Second
	jwtLifetime          = 9 * time.Minute
	tokenRefreshLeadTime = 5 * time.Minute
)

type cachedInstToken struct {
	token     string
	expiresAt time.Time
	gen       uint64
}

type appClient struct {
	baseClient
	exchangeMu sync.Mutex
	mu         sync.Mutex
	hasKey     bool
	keyGen     uint64
	cachedKey  *rsa.PrivateKey
	instGen    uint64
	instIDs    map[string]int64
	tokenGen   uint64
	tokens     map[int64]cachedInstToken
	seenTokens map[string]struct{}
}

func newAppClient(profile model.AuthProfile, store secret.Store, httpClient *http.Client) (forge.Forge, error) {
	if profile.AppID <= 0 || profile.InstallationID < 0 || strings.TrimSpace(profile.PrivateKeySecret) == "" {
		return nil, errors.New("invalid github-app forge profile: require positive app_id, non-negative installation_id, and non-empty private_key_secret")
	}
	base, err := newBaseClient(profile, store, httpClient)
	if err != nil {
		return nil, err
	}
	c := &appClient{
		baseClient: base,
		instIDs:    make(map[string]int64),
		tokens:     make(map[int64]cachedInstToken),
		seenTokens: make(map[string]struct{}),
	}
	c.tokenFn = c.GitToken
	c.scrubExtra = c.scrubTokens
	return c, nil
}

func (c *appClient) Name() string { return "github-app" }

func (c *appClient) WhoAmI(ctx context.Context) (model.Identity, error) {
	jwtStr, _, err := c.signJWT(ctx)
	if err != nil {
		return model.Identity{}, err
	}
	var appResp struct {
		Slug string `json:"slug"`
	}
	if _, _, err := c.doJSON(ctx, http.MethodGet, c.baseURL+"/app", nil, jwtStr, &appResp); err != nil {
		return model.Identity{}, err
	}
	slug := strings.TrimSpace(appResp.Slug)
	if slug == "" {
		return model.Identity{}, errors.New("invalid /app response: empty slug")
	}
	return model.Identity{
		Login:   slug + "[bot]",
		AppSlug: slug,
		IsApp:   true,
	}, nil
}

func (c *appClient) GitToken(ctx context.Context) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	owner := ""
	if c.profile.InstallationID == 0 {
		repo := forge.RepoFromContext(ctx)
		if repo == "" {
			return "", errors.New("github-app installation_id is omitted and no repository context was provided")
		}
		var err error
		owner, _, err = gitops.ValidateRepoSlug(repo)
		if err != nil {
			return "", err
		}
	}

	if instID, ok := c.resolveCachedInstallationID(owner); ok {
		if tok, ok := c.cachedValidToken(instID); ok {
			return tok, nil
		}
	}

	c.exchangeMu.Lock()
	defer c.exchangeMu.Unlock()

	instID, err := c.resolveInstallationIDLocked(ctx, owner)
	if err != nil {
		return "", err
	}
	if tok, ok := c.cachedValidToken(instID); ok {
		return tok, nil
	}

	jwtStr, resolvedGen, err := c.signJWT(ctx)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.baseURL, instID)
	var resp struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if st, _, err := c.doJSON(ctx, http.MethodPost, endpoint, nil, jwtStr, &resp); err != nil {
		if c.profile.InstallationID == 0 && st == http.StatusNotFound {
			c.dropCachedInstallationID(owner)
		}
		return "", err
	}
	if strings.TrimSpace(resp.Token) == "" {
		return "", errors.New("invalid installation access_tokens response: empty token")
	}

	c.mu.Lock()
	c.seenTokens[resp.Token] = struct{}{}
	if c.store.Generation(c.profile.PrivateKeySecret) == resolvedGen {
		if c.tokenGen != resolvedGen {
			c.tokens = make(map[int64]cachedInstToken)
			c.tokenGen = resolvedGen
		}
		c.tokens[instID] = cachedInstToken{
			token:     resp.Token,
			expiresAt: resp.ExpiresAt,
			gen:       resolvedGen,
		}
	}
	c.mu.Unlock()
	return resp.Token, nil
}

func (c *appClient) Health(ctx context.Context, repo string) error {
	if repo != "" {
		if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
			return err
		}
	}
	if _, err := c.WhoAmI(ctx); err != nil {
		return err
	}
	if repo == "" {
		if c.profile.InstallationID > 0 {
			_, err := c.GitToken(ctx)
			return err
		}
		return nil
	}
	tok, err := c.GitToken(forge.WithRepo(ctx, repo))
	if err != nil {
		return err
	}
	return c.checkRepoHealth(ctx, repo, tok)
}

func (c *appClient) SubmitReview(ctx context.Context, repo string, pr int, req forge.SubmitReviewRequest) (forge.SubmitReviewResult, error) {
	if err := validateRepoPR(repo, pr); err != nil {
		return forge.SubmitReviewResult{}, err
	}
	return c.submitReview(ctx, repo, pr, reviewEvent(req.Verdict), req)
}

func (c *appClient) PublishCheckRun(ctx context.Context, repo string, req forge.CheckRunRequest) error {
	if _, _, err := gitops.ValidateRepoSlug(repo); err != nil {
		return err
	}
	ctx = forge.WithRepo(ctx, repo)
	if strings.TrimSpace(req.HeadSHA) == "" {
		return errors.New("check run head_sha is empty")
	}
	payload, err := json.Marshal(struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion,omitempty"`
		Output     struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	}{
		Name:       cmp.Or(req.Name, "auto-review"),
		HeadSHA:    req.HeadSHA,
		Status:     cmp.Or(req.Status, "completed"),
		Conclusion: req.Conclusion,
		Output: struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		}{Title: req.Title, Summary: req.Summary},
	})
	if err != nil {
		return err
	}
	_, _, err = c.doJSON(ctx, http.MethodPost, fmt.Sprintf("%s/repos/%s/check-runs", c.baseURL, repo), bytes.NewReader(payload), "", nil)
	return err
}

func (c *appClient) resolveCachedInstallationID(owner string) (int64, bool) {
	if c.profile.InstallationID > 0 {
		return c.profile.InstallationID, true
	}
	ownerKey := strings.ToLower(strings.TrimSpace(owner))
	if ownerKey == "" {
		return 0, false
	}
	gen := c.store.Generation(c.profile.PrivateKeySecret)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.instGen != gen {
		return 0, false
	}
	id, ok := c.instIDs[ownerKey]
	return id, ok && id > 0
}

func (c *appClient) dropCachedInstallationID(owner string) {
	ownerKey := strings.ToLower(strings.TrimSpace(owner))
	if ownerKey == "" {
		return
	}
	c.mu.Lock()
	delete(c.instIDs, ownerKey)
	c.mu.Unlock()
}

func (c *appClient) resolveInstallationIDLocked(ctx context.Context, owner string) (int64, error) {
	if id, ok := c.resolveCachedInstallationID(owner); ok {
		return id, nil
	}
	jwtStr, resolvedGen, err := c.signJWT(ctx)
	if err != nil {
		return 0, err
	}
	discovered := make(map[string]int64)
	nextURL := c.baseURL + "/app/installations?per_page=100"
	for page := 0; nextURL != "" && page < 100; page++ {
		var items []struct {
			ID      int64 `json:"id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
		}
		_, hdr, err := c.doReq(ctx, http.MethodGet, nextURL, nil, jwtStr, "", &items)
		if err != nil {
			return 0, err
		}
		for _, item := range items {
			login := strings.ToLower(strings.TrimSpace(item.Account.Login))
			if item.ID > 0 && login != "" {
				discovered[login] = item.ID
			}
		}
		nextURL = c.resolveNextLink(hdr.Get("Link"))
	}
	c.mu.Lock()
	if c.store.Generation(c.profile.PrivateKeySecret) == resolvedGen {
		c.instIDs = discovered
		c.instGen = resolvedGen
	}
	c.mu.Unlock()
	ownerKey := strings.ToLower(strings.TrimSpace(owner))
	id, ok := discovered[ownerKey]
	if !ok || id <= 0 {
		return 0, fmt.Errorf("no github-app installation found for owner %q", owner)
	}
	return id, nil
}

func (c *appClient) cachedValidToken(instID int64) (string, bool) {
	if instID <= 0 {
		return "", false
	}
	gen := c.store.Generation(c.profile.PrivateKeySecret)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokenGen != gen {
		return "", false
	}
	entry, ok := c.tokens[instID]
	if !ok || entry.gen != gen {
		return "", false
	}
	if !time.Now().Add(tokenRefreshLeadTime).Before(entry.expiresAt) {
		return "", false
	}
	return entry.token, true
}

func (c *appClient) signJWT(ctx context.Context) (string, uint64, error) {
	key, gen, err := c.resolvePrivateKey(ctx)
	if err != nil {
		return "", 0, err
	}
	now := time.Now()
	hdrBytes, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{Alg: "RS256", Typ: "JWT"})
	if err != nil {
		return "", 0, err
	}
	payBytes, err := json.Marshal(struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}{
		IAT: now.Add(-jwtSkewOffset).Unix(),
		EXP: now.Add(jwtLifetime).Unix(),
		ISS: strconv.FormatInt(c.profile.AppID, 10),
	})
	if err != nil {
		return "", 0, err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", 0, c.scrubErr(fmt.Errorf("sign github-app JWT: %w", err))
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), gen, nil
}

func (c *appClient) resolvePrivateKey(ctx context.Context) (*rsa.PrivateKey, uint64, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	gen := c.store.Generation(c.profile.PrivateKeySecret)
	c.mu.Lock()
	if c.hasKey && c.keyGen == gen {
		key := c.cachedKey
		c.mu.Unlock()
		return key, gen, nil
	}
	c.mu.Unlock()

	raw, ok := c.store.Resolve(ctx, c.profile.PrivateKeySecret)
	if !ok || len(raw) == 0 {
		return nil, 0, fmt.Errorf("%w: %s", model.ErrSecretNotFound, c.profile.PrivateKeySecret)
	}
	if sc := c.store.Scrubber(); sc != nil {
		sc.Add(raw)
	}
	key, err := parseRSAPrivateKey(raw)
	if err != nil {
		return nil, 0, c.scrubErr(err, string(raw))
	}

	c.mu.Lock()
	if c.store.Generation(c.profile.PrivateKeySecret) == gen {
		c.cachedKey = key
		c.keyGen = gen
		c.hasKey = true
	}
	c.mu.Unlock()
	return key, gen, nil
}

func (c *appClient) scrubTokens(msg string) string {
	c.mu.Lock()
	toks := make([]string, 0, len(c.seenTokens))
	for tok := range c.seenTokens {
		if tok != "" {
			toks = append(toks, tok)
		}
	}
	c.mu.Unlock()
	for _, tok := range toks {
		msg = strings.ReplaceAll(msg, tok, "[REDACTED]")
	}
	return msg
}

func parseRSAPrivateKey(raw []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("invalid github-app private key: missing PEM block")
	}
	switch block.Type {
	case "RSA " + "PRIVATE KEY":
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid github-app PKCS#1 private key")
		}
		return key, nil
	case "PRIVATE " + "KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid github-app PKCS#8 private key")
		}
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("invalid github-app PKCS#8 key: expected RSA private key")
		}
		return rsaKey, nil
	default:
		return nil, fmt.Errorf("unsupported github-app PEM block type %q", block.Type)
	}
}
