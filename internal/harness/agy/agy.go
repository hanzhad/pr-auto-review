package agy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const (
	harnessName   = "agy"
	defaultModel  = "auto"
	agyCfgDir     = ".gemini/antigravity-cli"
	agySettings   = agyCfgDir + "/settings.json"
	agyOAuthToken = agyCfgDir + "/antigravity-oauth-token"
)

var (
	supportedModels = []string{
		"auto",
		"flash",
		"flash-low",
		"flash-high",
		"flash-lite",
		"flash-3.8",
		"flash-3.8-low",
		"flash-3.8-high",
		"hydrogen",
		"hydrogen-low",
		"hydrogen-medium",
		"hydrogen-xhigh",
		"neon",
		"neon-low",
		"neon-medium",
		"neon-xhigh",
		"carbon",
		"carbon-low",
		"carbon-medium",
		"pro",
		"argon",
		"argon-low",
		"argon-high",
		"orchestrator",
		"orchestrator-argon",
		"orchestrator-neon",
		"sonnet",
		"opus",
	}

	modelTable = map[string]string{
		"auto":               "gemini-4-hydrogen-high",
		"flash-low":          "gemini-4-hydrogen-low",
		"flash":              "gemini-4-hydrogen-medium",
		"flash-high":         "gemini-4-hydrogen-high",
		"flash-lite":         "gemini-4-flash-lite",
		"flash-3.8-low":      "gemini-3.8-flash-low",
		"flash-3.8":          "gemini-3.8-flash-medium",
		"flash-3.8-high":     "gemini-3.8-flash-high",
		"hydrogen-low":       "gemini-4-hydrogen-low",
		"hydrogen-medium":    "gemini-4-hydrogen-medium",
		"hydrogen":           "gemini-4-hydrogen-high",
		"hydrogen-xhigh":     "gemini-4-hydrogen-xhigh",
		"neon-low":           "gemini-4-neon-low",
		"neon-medium":        "gemini-4-neon-medium",
		"neon":               "gemini-4-neon-high",
		"neon-xhigh":         "gemini-4-neon-xhigh",
		"pro":                "gemini-4-carbon-high",
		"carbon-low":         "gemini-4-carbon-low",
		"carbon-medium":      "gemini-4-carbon-medium",
		"carbon":             "gemini-4-carbon-high",
		"argon-low":          "gemini-4-argon-low",
		"argon":              "gemini-4-argon-medium",
		"argon-high":         "gemini-4-argon-high",
		"orchestrator":       "gemini-pro-orchestrator",
		"orchestrator-argon": "gemini-pro-orchestrator-argon",
		"orchestrator-neon":  "gemini-pro-orchestrator-neon",
		"sonnet":             "claude-sonnet-5-5-medium",
		"opus":               "claude-opus-5-5-medium",
	}

	backendBaseAliases = map[string]string{
		"gemini-4-hydrogen":             "hydrogen",
		"gemini-4-neon":                 "neon",
		"gemini-4-carbon":               "carbon",
		"gemini-4-argon":                "argon",
		"gemini-3.8-flash":              "flash-3.8",
		"gemini-3.5-flash":              "flash-3.8",
		"gemini-4-flash-lite":           "flash-lite",
		"gemini-pro-orchestrator":       "orchestrator",
		"gemini-pro-orchestrator-argon": "orchestrator-argon",
		"gemini-pro-orchestrator-neon":  "orchestrator-neon",
		"claude-sonnet-5-5":             "sonnet",
		"claude-opus-5-5":               "opus",
	}

	effortPrefixes = map[string]struct {
		prefix  string
		efforts []string
	}{
		"flash":     {prefix: "gemini-4-hydrogen", efforts: []string{"low", "medium", "high", "xhigh"}},
		"hydrogen":  {prefix: "gemini-4-hydrogen", efforts: []string{"low", "medium", "high", "xhigh"}},
		"neon":      {prefix: "gemini-4-neon", efforts: []string{"low", "medium", "high", "xhigh"}},
		"carbon":    {prefix: "gemini-4-carbon", efforts: []string{"low", "medium", "high"}},
		"pro":       {prefix: "gemini-4-carbon", efforts: []string{"low", "medium", "high"}},
		"argon":     {prefix: "gemini-4-argon", efforts: []string{"low", "medium", "high"}},
		"flash-3.8": {prefix: "gemini-3.8-flash", efforts: []string{"low", "medium", "high"}},
	}

	explicitEffortBases = map[string]bool{
		"auto":               true,
		"flash-lite":         true,
		"orchestrator":       true,
		"orchestrator-argon": true,
		"orchestrator-neon":  true,
		"sonnet":             true,
		"opus":               true,
	}

	validEfforts = []string{"low", "medium", "high", "xhigh", "max"}

	strippedEnvKeys = map[string]bool{
		"ANTHROPIC_API_KEY":       true,
		"ANTHROPIC_AUTH_TOKEN":    true,
		"CLAUDE_CODE_OAUTH_TOKEN": true,
		"GEMINI_API_KEY":          true,
		"GOOGLE_API_KEY":          true,
		"GH_TOKEN":                true,
		"GITHUB_TOKEN":            true,
		"GH_ENTERPRISE_TOKEN":     true,
		"LINEAR_API_KEY":          true,
	}
)

// Harness implements the Antigravity (agy) CLI review backend.
type Harness struct {
	profile model.AuthProfile
	store   secret.Store
	binary  string
	runner  sandbox.Runner
}

// New constructs an Antigravity harness adapter.
func New(profile model.AuthProfile, store secret.Store, binary string, runners ...sandbox.Runner) (harness.Harness, error) {
	if profile.Kind != harnessName {
		return nil, fmt.Errorf("agy: invalid profile kind %q", profile.Kind)
	}
	if profile.TokenSecret != "" && store == nil {
		return nil, errors.New("agy: secret store required when token_secret is set")
	}
	return &Harness{
		profile: profile,
		store:   store,
		binary:  cmp.Or(strings.TrimSpace(binary), "agy"),
		runner:  harness.SelectRunner(runners),
	}, nil
}

func (*Harness) Name() string         { return harnessName }
func (*Harness) Aliases() []string    { return []string{"antigravity"} }
func (*Harness) Models() []string     { return slices.Clone(supportedModels) }
func (*Harness) DefaultModel() string { return defaultModel }

// ResolveModel validates an agy model alias or backend ID with optional :effort suffix.
func (*Harness) ResolveModel(raw string) (harness.ResolvedModel, error) {
	if raw == "" {
		raw = defaultModel
	}
	if err := harness.ValidateModelSyntax(raw); err != nil {
		return harness.ResolvedModel{}, fmt.Errorf("agy: unsupported model %q: %w", raw, err)
	}
	base, eff, hasColon := strings.Cut(raw, ":")
	if !hasColon {
		if id, ok := modelTable[raw]; ok {
			return harness.ResolvedModel{Alias: raw, ID: id}, nil
		}
		if alias, ok := backendBaseAliases[raw]; ok {
			return harness.ResolvedModel{Alias: alias, ID: modelTable[alias]}, nil
		}
		for _, alias := range supportedModels {
			if modelTable[alias] == raw {
				return harness.ResolvedModel{Alias: alias, ID: raw}, nil
			}
		}
		return harness.ResolvedModel{Alias: raw, ID: raw}, nil
	}
	if base == "" || eff == "" || strings.Contains(eff, ":") {
		return harness.ResolvedModel{}, fmt.Errorf("agy: unsupported model %q", raw)
	}
	if err := harness.ValidateModelSyntax(base); err != nil {
		return harness.ResolvedModel{}, fmt.Errorf("agy: unsupported model %q: %w", raw, err)
	}
	if !slices.Contains(validEfforts, eff) {
		return harness.ResolvedModel{}, fmt.Errorf("agy: unsupported effort %q for model %q", eff, base)
	}
	normBase := cmp.Or(backendBaseAliases[base], base)
	if spec, ok := effortPrefixes[normBase]; ok {
		if slices.Contains(spec.efforts, eff) {
			alias := normBase
			if _, ok := modelTable[normBase+"-"+eff]; ok {
				alias = normBase + "-" + eff
			}
			return harness.ResolvedModel{Alias: alias, ID: spec.prefix + "-" + eff}, nil
		}
		return harness.ResolvedModel{Alias: normBase, ID: modelTable[normBase], Effort: eff}, nil
	}
	if explicitEffortBases[normBase] {
		return harness.ResolvedModel{Alias: normBase, ID: modelTable[normBase], Effort: eff}, nil
	}
	if id, ok := modelTable[normBase]; ok {
		return harness.ResolvedModel{Alias: normBase, ID: id, Effort: eff}, nil
	}
	return harness.ResolvedModel{Alias: base, ID: base, Effort: eff}, nil
}

// Probe verifies the agy CLI binary and optional OAuth secret with a scrubbed environment.
func (h *Harness) Probe(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sc := h.scrubber()

	binPath, err := exec.LookPath(h.binary)
	if err != nil {
		return fmt.Errorf("agy: binary %q unavailable: %s", h.binary, sc.Scrub(err.Error()))
	}

	if h.profile.TokenSecret != "" {
		tok, ok := h.store.Resolve(ctx, h.profile.TokenSecret)
		if !ok || len(tok) == 0 {
			return fmt.Errorf("agy: secret %q: %w", h.profile.TokenSecret, model.ErrSecretNotFound)
		}
		sc.Add(tok)
	}

	cmd := exec.CommandContext(ctx, binPath, "--version")
	cmd.Env = buildProbeEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return fmt.Errorf("agy probe failed: %s (%s)", sc.Scrub(err.Error()), sc.Scrub(detail))
		}
		return fmt.Errorf("agy probe failed: %s", sc.Scrub(err.Error()))
	}
	return nil
}

func (h *Harness) scrubber() *secret.Scrubber { return harness.ScrubberOf(h.store) }
func (*Harness) ParseVerdict(reviewText string) model.Verdict {
	return harness.ParseVerdict(reviewText)
}

type agyEnvelope struct {
	Response string `json:"response"`
	Result   string `json:"result"`
	Error    *struct {
		Type, Message string
		Code          int
	} `json:"error"`
	DeniedActions []json.RawMessage `json:"denied_actions"`
	Usage         struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Stats struct {
		OutputTokens int `json:"outputTokens"`
		Models       map[string]struct {
			Tokens struct {
				Candidates int `json:"candidates"`
			} `json:"tokens"`
		} `json:"models"`
	} `json:"stats"`
}

func (h *Harness) ExtractError(stdout, stderr []byte) string {
	sc := h.scrubber()
	var env agyEnvelope
	if len(stdout) > 0 && json.Unmarshal(stdout, &env) == nil && env.Error != nil {
		return sc.Scrub(fmt.Sprintf("%d %s: %s", env.Error.Code, env.Error.Type, env.Error.Message))
	}
	return harness.PlainError(sc, stdout, stderr)
}

func (h *Harness) Execute(ctx context.Context, req harness.InvocationRequest) (harness.ReviewOutput, error) {
	var env agyEnvelope
	res, tok, err := harness.ExecuteJSON(ctx, "agy", h.store, h.profile.TokenSecret, h.runner, req, func(tok []byte) (harness.InvocationSpec, error) {
		cfg, _ := json.Marshal(map[string]any{
			"trustedWorkspaces": []string{req.WorkDir},
			"toolPermission":    "request-review",
			"permissions": map[string]any{
				"allow": []string{"read_file(" + req.WorkDir + ")", "read_file(" + filepath.Join(req.HomeDir, "tmp") + ")"},
				"deny":  []string{"command(*)", "write_file(*)", "read_url(*)", "execute_url(*)", "download_url(*)", "mcp(*)"},
			},
		})
		seeds := map[string]harness.SeedFile{agySettings: {RelPath: agySettings, Content: cfg, Mode: 0o600}}
		var harvest []string
		var hMax int64
		if len(tok) > 0 {
			seeds[agyOAuthToken] = harness.SeedFile{RelPath: agyOAuthToken, Content: tok, Mode: 0o600}
			harvest, hMax = []string{agyOAuthToken}, 65536
		}
		p := req.Task
		if req.Guidance != "" {
			p = req.Guidance + "\n\n" + req.Task
		}
		args := []string{"-p", p, "--model", cmp.Or(req.Model.ID, req.Model.Alias, defaultModel)}
		if req.Model.Effort != "" {
			args = append(args, "--effort", req.Model.Effort)
		}
		return harness.InvocationSpec{Binary: h.binary, Args: append(args, "--disable-slash-commands", "--output-format", "json"), StripEnv: harness.CommonStripEnv, SeedFiles: seeds, HarvestFiles: harvest, HarvestMaxBytes: hMax}, nil
	}, &env, func(parsed bool, stdout, stderr []byte, runErr error) error {
		detail := h.ExtractError(stdout, stderr)
		if parsed && env.Error != nil {
			typ := strings.ToLower(env.Error.Type)
			msg := strings.ToLower(env.Error.Message)
			if env.Error.Code == 401 || isAuthText(typ) {
				return fmt.Errorf("%w: %s", model.ErrAuthFault, detail)
			}
			if env.Error.Code == 404 || isModelInvalidText(msg) {
				return fmt.Errorf("%w: %s", model.ErrModelInvalid, detail)
			}
			if env.Error.Code == 429 || isQuotaText(typ) || isQuotaText(msg) {
				return model.QuotaExhaustedError{RetryAfter: harness.ParseRetryAfter(env.Error.Message), Message: detail}
			}
			return nil
		}
		if !parsed && runErr != nil {
			low := strings.ToLower(detail)
			if isModelInvalidText(low) {
				return fmt.Errorf("%w: %s", model.ErrModelInvalid, detail)
			}
			if isQuotaText(low) {
				return model.QuotaExhaustedError{RetryAfter: harness.ParseRetryAfter(detail), Message: detail}
			}
			if isAuthText(low) {
				return fmt.Errorf("%w: %s", model.ErrAuthFault, detail)
			}
		}
		return nil
	}, h.ExtractError)
	if len(tok) > 0 {
		if b := bytes.TrimRight(res.Harvested[agyOAuthToken], "\r\n"); len(b) > 0 && !bytes.Equal(b, tok) {
			wCtx, cancel := context.WithTimeout(context.WithoutCancel(cmp.Or(ctx, context.Background())), 5*time.Second)
			defer cancel()
			_ = h.store.Set(wCtx, h.profile.TokenSecret, b)
			h.scrubber().Add(b)
		}
	}
	if err != nil {
		return harness.ReviewOutput{}, err
	}
	if env.Error != nil || len(env.DeniedActions) > 0 {
		return harness.ReviewOutput{}, fmt.Errorf("agy: %s", h.ExtractError(res.Stdout, res.Stderr))
	}
	var sum int
	for _, m := range env.Stats.Models {
		sum += m.Tokens.Candidates
	}
	text := cmp.Or(env.Response, env.Result)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return harness.ReviewOutput{}, errors.New("agy: empty output")
	}
	outTokens := max(env.Usage.OutputTokens, env.Stats.OutputTokens, sum)
	if outTokens < 1 {
		outTokens = len(trimmed)
	}
	return harness.ReviewOutput{RawResult: text, OutputTokens: outTokens, Harvested: res.Harvested}, nil
}

func buildProbeEnv() []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw))
	for _, entry := range raw {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || strippedEnvKeys[key] {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func isModelInvalidText(low string) bool {
	return strings.Contains(low, "model not found") || strings.Contains(low, "unknown model") || strings.Contains(low, "invalid model") || strings.Contains(low, "unsupported model")
}

func isQuotaText(low string) bool {
	return strings.Contains(low, "rate limit") || strings.Contains(low, "ratelimit") || strings.Contains(low, "rate_limit") || strings.Contains(low, "quota") || strings.Contains(low, "resource_exhausted") || strings.Contains(low, "resource exhausted") || strings.Contains(low, "too many requests")
}

func isAuthText(low string) bool {
	return strings.Contains(low, "unauthenticated") ||
		strings.Contains(low, "unauthorized") ||
		strings.Contains(low, "invalid api key") ||
		strings.Contains(low, "api key") ||
		strings.Contains(low, "authentication failed") ||
		strings.Contains(low, "authentication error") ||
		strings.Contains(low, "authenticationerror") ||
		strings.Contains(low, "auth failed") ||
		strings.Contains(low, "auth error") ||
		strings.Contains(low, "autherror") ||
		strings.Contains(low, "not authenticated") ||
		strings.Contains(low, "login required") ||
		strings.Contains(low, "token expired") ||
		strings.Contains(low, "invalid token") ||
		strings.Contains(low, "permission denied")
}
