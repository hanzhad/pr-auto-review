package claudecode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const (
	harnessName  = "claude-code"
	defaultModel = "sonnet"
)

var (
	supportedModels = []string{"sonnet", "opus", "haiku"}
	strippedEnvKeys = map[string]bool{
		"ANTHROPIC_API_KEY":       true,
		"ANTHROPIC_AUTH_TOKEN":    true,
		"CLAUDE_CODE_OAUTH_TOKEN": true,
		"GH_TOKEN":                true,
		"GITHUB_TOKEN":            true,
		"GH_ENTERPRISE_TOKEN":     true,
		"LINEAR_API_KEY":          true,
	}
)

// Harness implements the Claude Code CLI review backend.
type Harness struct {
	profile model.AuthProfile
	store   secret.Store
	binary  string
	runner  sandbox.Runner
}

// New constructs a Claude Code harness adapter.
func New(profile model.AuthProfile, store secret.Store, binary string, runners ...sandbox.Runner) (harness.Harness, error) {
	if profile.Kind != harnessName {
		return nil, fmt.Errorf("claudecode: invalid profile kind %q", profile.Kind)
	}
	if profile.TokenSecret != "" && store == nil {
		return nil, errors.New("claudecode: secret store required when token_secret is set")
	}
	return &Harness{
		profile: profile,
		store:   store,
		binary:  cmp.Or(strings.TrimSpace(binary), "claude"),
		runner:  harness.SelectRunner(runners),
	}, nil
}

func (*Harness) Name() string         { return harnessName }
func (*Harness) Aliases() []string    { return []string{"claude"} }
func (*Harness) Models() []string     { return slices.Clone(supportedModels) }
func (*Harness) DefaultModel() string { return defaultModel }

// ResolveModel validates a Claude Code model alias without effort suffixes.
func (*Harness) ResolveModel(raw string) (harness.ResolvedModel, error) {
	if raw == "" {
		raw = defaultModel
	}
	if err := harness.ValidateModelSyntax(raw); err != nil {
		return harness.ResolvedModel{}, fmt.Errorf("claudecode: unsupported model %q: %w", raw, err)
	}
	if strings.Contains(raw, ":") {
		return harness.ResolvedModel{}, fmt.Errorf("claudecode: effort suffix not supported in model %q", raw)
	}
	return harness.ResolvedModel{Alias: raw, ID: raw}, nil
}

// Probe verifies the Claude CLI binary and optional OAuth secret with a scrubbed environment.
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
		return fmt.Errorf("claudecode: binary %q unavailable: %s", h.binary, sc.Scrub(err.Error()))
	}

	var oauthToken string
	if h.profile.TokenSecret != "" {
		tok, ok := h.store.Resolve(ctx, h.profile.TokenSecret)
		if !ok || len(tok) == 0 {
			return fmt.Errorf("claudecode: secret %q: %w", h.profile.TokenSecret, model.ErrSecretNotFound)
		}
		sc.Add(tok)
		oauthToken = string(tok)
	}

	cmd := exec.CommandContext(ctx, binPath, "--version")
	cmd.Env = buildProbeEnv(oauthToken)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return fmt.Errorf("claudecode probe failed: %s (%s)", sc.Scrub(err.Error()), sc.Scrub(detail))
		}
		return fmt.Errorf("claudecode probe failed: %s", sc.Scrub(err.Error()))
	}
	return nil
}

func (h *Harness) scrubber() *secret.Scrubber { return harness.ScrubberOf(h.store) }
func (*Harness) ParseVerdict(reviewText string) model.Verdict {
	return harness.ParseVerdict(reviewText)
}

type claudeEnvelope struct {
	Type           string  `json:"type"`
	Subtype        string  `json:"subtype"`
	IsError        bool    `json:"is_error"`
	APIErrorStatus *int    `json:"api_error_status"`
	Result         string  `json:"result"`
	TotalCostUSD   float64 `json:"total_cost_usd"`
	Usage          struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	ModelUsage map[string]struct {
		OutputTokens int `json:"outputTokens"`
	} `json:"modelUsage"`
}

func (h *Harness) ExtractError(stdout, stderr []byte) string {
	sc := h.scrubber()
	var env claudeEnvelope
	if len(stdout) > 0 && json.Unmarshal(stdout, &env) == nil && (env.IsError || env.APIErrorStatus != nil) {
		if msg := strings.TrimSpace(env.Result); env.APIErrorStatus != nil {
			return sc.Scrub(fmt.Sprintf("status %d: %s", *env.APIErrorStatus, msg))
		} else if msg != "" {
			return sc.Scrub(msg)
		}
	}
	return harness.PlainError(sc, stdout, stderr)
}

func (h *Harness) Execute(ctx context.Context, req harness.InvocationRequest) (harness.ReviewOutput, error) {
	var env claudeEnvelope
	res, _, err := harness.ExecuteJSON(ctx, "claudecode", h.store, h.profile.TokenSecret, h.runner, req, func(tok []byte) (harness.InvocationSpec, error) {
		strip := slices.DeleteFunc(slices.Clone(harness.CommonStripEnv), func(k string) bool { return len(tok) > 0 && k == "CLAUDE_CODE_OAUTH_TOKEN" })
		var extra []string
		if len(tok) > 0 {
			extra = []string{"CLAUDE_CODE_OAUTH_TOKEN=" + string(tok)}
		}
		return harness.InvocationSpec{
			Binary: h.binary, ExtraEnv: extra, StripEnv: strip,
			Args: []string{"-p", req.Task, "--model", cmp.Or(req.Model.ID, req.Model.Alias, defaultModel), "--append-system-prompt", req.Guidance, "--tools", "Read,Grep,Glob", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--output-format", "json"},
		}, nil
	}, &env, func(parsed bool, stdout, stderr []byte, runErr error) error {
		detail := h.ExtractError(stdout, stderr)
		if parsed {
			if env.APIErrorStatus != nil {
				switch *env.APIErrorStatus {
				case 401:
					return fmt.Errorf("%w: %s", model.ErrAuthFault, detail)
				case 404:
					return fmt.Errorf("%w: %s", model.ErrModelInvalid, detail)
				case 429:
					return model.QuotaExhaustedError{RetryAfter: harness.ParseRetryAfter(env.Result), Message: detail}
				}
			}
			var sum int
			for _, m := range env.ModelUsage {
				sum += m.OutputTokens
			}
			if env.IsError || max(env.Usage.OutputTokens, sum) < 1 {
				return classifyClaudeText(env.Result, detail)
			}
			return nil
		}
		if runErr != nil {
			return classifyClaudeText(detail, detail)
		}
		return nil
	}, h.ExtractError)
	if err != nil {
		return harness.ReviewOutput{}, err
	}
	if env.IsError || env.Type != "result" || env.Subtype != "success" || strings.TrimSpace(env.Result) == "" {
		return harness.ReviewOutput{}, fmt.Errorf("claudecode: invalid output (%s)", h.ExtractError(res.Stdout, res.Stderr))
	}
	var sum int
	for _, m := range env.ModelUsage {
		sum += m.OutputTokens
	}
	if outTokens := max(env.Usage.OutputTokens, sum); outTokens < 1 {
		return harness.ReviewOutput{}, errors.New("claudecode: zero output tokens")
	} else {
		return harness.ReviewOutput{RawResult: env.Result, OutputTokens: outTokens, CostUSD: env.TotalCostUSD, Harvested: res.Harvested}, nil
	}
}

func buildProbeEnv(oauthToken string) []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+1)
	for _, entry := range raw {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || strippedEnvKeys[key] {
			continue
		}
		env = append(env, entry)
	}
	if oauthToken != "" {
		env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+oauthToken)
	}
	return env
}

func classifyClaudeText(text, detail string) error {
	low := strings.ToLower(text)
	if strings.Contains(low, "model not found") || strings.Contains(low, "unknown model") || strings.Contains(low, "invalid model") || strings.Contains(low, "unsupported model") {
		return fmt.Errorf("%w: %s", model.ErrModelInvalid, detail)
	}
	if strings.Contains(low, "hit your limit") || strings.Contains(low, "session limit") || strings.Contains(low, "usage limit") || strings.Contains(low, "rate limit") || strings.Contains(low, "quota") || strings.Contains(low, "too many requests") {
		return model.QuotaExhaustedError{RetryAfter: harness.ParseRetryAfter(text), Message: detail}
	}
	if strings.Contains(low, "invalid api key") || strings.Contains(low, "unauthorized") || strings.Contains(low, "unauthenticated") || strings.Contains(low, "not logged in") || strings.Contains(low, "authentication failed") || strings.Contains(low, "authentication error") || strings.Contains(low, "auth failed") || strings.Contains(low, "auth error") || strings.Contains(low, "not authenticated") || strings.Contains(low, "login required") || strings.Contains(low, "token expired") || strings.Contains(low, "invalid token") {
		return fmt.Errorf("%w: %s", model.ErrAuthFault, detail)
	}
	return nil
}
