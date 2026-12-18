package claudecode

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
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
}

// New constructs a Claude Code harness adapter.
func New(profile model.AuthProfile, store secret.Store, binary string) (harness.Harness, error) {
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
	if !slices.Contains(supportedModels, raw) {
		return harness.ResolvedModel{}, fmt.Errorf("claudecode: unsupported model %q", raw)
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

func (h *Harness) scrubber() *secret.Scrubber {
	if h.store != nil && h.store.Scrubber() != nil {
		return h.store.Scrubber()
	}
	return secret.NewScrubber()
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
