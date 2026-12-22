package agy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/agy"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type fakeRunner struct {
	called bool
	req    sandbox.RunRequest
	res    sandbox.RunResult
	err    error
	onRun  func()
}

func (f *fakeRunner) Run(_ context.Context, req sandbox.RunRequest) (sandbox.RunResult, error) {
	f.called = true
	f.req = req
	if f.onRun != nil {
		f.onRun()
	}
	return f.res, f.err
}

func readAgyFixture(t *testing.T, name string) []byte {
	t.Helper()
	p := filepath.Join("..", "..", "..", "tests", "fixtures", "auto-review", "harness", "agy", name)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture %s: %v", p, err)
	}
	return data
}

func TestExecuteInvocationSettingsAndSuccess(t *testing.T) {
	ctx := context.Background()
	successJSON := readAgyFixture(t, "success.json")

	t.Run("explicit_effort_and_readonly_settings_seed", func(t *testing.T) {
		runner := &fakeRunner{res: sandbox.RunResult{Stdout: successJSON, ExitCode: 0}}
		h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "/opt/bin/agy", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rm, err := h.ResolveModel("orchestrator:high")
		if err != nil {
			t.Fatalf("ResolveModel: %v", err)
		}
		req := harness.InvocationRequest{
			Model:    rm,
			Task:     "Review PR #7",
			Guidance: "Read-only guidance",
			WorkDir:  "/var/cache/auto-review-material/m2",
			HomeDir:  "/tmp/agy-home-2",
		}
		out, err := h.Execute(ctx, req)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !runner.called {
			t.Fatal("expected runner.Run to be called")
		}
		if runner.req.Binary != "/opt/bin/agy" {
			t.Fatalf("Binary = %q, want /opt/bin/agy", runner.req.Binary)
		}
		wantArgs := []string{
			"-p", req.Guidance + "\n\n" + req.Task,
			"--model", rm.ID,
			"--effort", "high",
			"--disable-slash-commands",
			"--output-format", "json",
		}
		if !slices.Equal(runner.req.Args, wantArgs) {
			t.Fatalf("Args = %#v, want %#v", runner.req.Args, wantArgs)
		}
		for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "GH_TOKEN"} {
			if !slices.Contains(runner.req.StripEnv, k) {
				t.Fatalf("StripEnv %v missing %q", runner.req.StripEnv, k)
			}
		}

		const settingsRel = ".gemini/antigravity-cli/settings.json"
		seed, ok := runner.req.SeedFiles[settingsRel]
		if !ok {
			t.Fatalf("SeedFiles missing %q: %+v", settingsRel, runner.req.SeedFiles)
		}
		if seed.Mode != 0o600 {
			t.Fatalf("settings.json Mode = %#o, want 0600", seed.Mode)
		}
		var cfg struct {
			Permissions struct {
				Allow []string `json:"allow"`
				Deny  []string `json:"deny"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal(seed.Content, &cfg); err != nil {
			t.Fatalf("unmarshal seeded settings.json: %v (%s)", err, string(seed.Content))
		}
		for _, wantAllow := range []string{
			fmt.Sprintf("read_file(%s)", req.WorkDir),
			fmt.Sprintf("read_file(%s)", filepath.Join(req.HomeDir, "tmp")),
		} {
			if !slices.Contains(cfg.Permissions.Allow, wantAllow) {
				t.Fatalf("permissions.allow %v missing %q", cfg.Permissions.Allow, wantAllow)
			}
		}
		for _, wantDeny := range []string{"command(*)", "write_file(*)", "read_url(*)", "execute_url(*)", "download_url(*)", "mcp(*)"} {
			if !slices.Contains(cfg.Permissions.Deny, wantDeny) {
				t.Fatalf("permissions.deny %v missing %q", cfg.Permissions.Deny, wantDeny)
			}
		}

		if !strings.HasPrefix(out.RawResult, "**1 finding.**") {
			t.Fatalf("RawResult = %q, want prefix **1 finding.**", out.RawResult)
		}
		if out.OutputTokens != 397 {
			t.Fatalf("OutputTokens = %d, want 397", out.OutputTokens)
		}
	})

	t.Run("no_effort_omits_effort_flag", func(t *testing.T) {
		runner := &fakeRunner{res: sandbox.RunResult{Stdout: successJSON, ExitCode: 0}}
		h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rm, err := h.ResolveModel("flash")
		if err != nil {
			t.Fatalf("ResolveModel: %v", err)
		}
		_, err = h.Execute(ctx, harness.InvocationRequest{
			Model:   rm,
			Task:    "Task only",
			WorkDir: "/tmp/w",
			HomeDir: "/tmp/h",
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if runner.req.Binary != "agy" {
			t.Fatalf("default Binary = %q, want agy", runner.req.Binary)
		}
		if slices.Contains(runner.req.Args, "--effort") {
			t.Fatalf("Args %v should omit --effort when Effort is empty", runner.req.Args)
		}
		wantArgs := []string{"-p", "Task only", "--model", rm.ID, "--disable-slash-commands", "--output-format", "json"}
		if !slices.Equal(runner.req.Args, wantArgs) {
			t.Fatalf("Args = %#v, want %#v", runner.req.Args, wantArgs)
		}
	})
}

func TestExecuteTokenSeedHarvestAndStoreUpdate(t *testing.T) {
	ctx := context.Background()
	successJSON := readAgyFixture(t, "success.json")
	const tokenRel = ".gemini/antigravity-cli/antigravity-oauth-token"
	initialTok := "agy-oauth-initial-" + strings.Repeat("K1", 8)
	refreshedTok := "agy-oauth-refreshed-" + strings.Repeat("M2", 8)

	t.Run("missing_secret_fails_before_runner", func(t *testing.T) {
		runner := &fakeRunner{}
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, secret.NewMemoryStore(), "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = h.Execute(ctx, harness.InvocationRequest{Model: harness.ResolvedModel{Alias: "auto", ID: "gemini-4-hydrogen-high"}, Task: "t", WorkDir: "/tmp/w", HomeDir: "/tmp/h"})
		if !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("expected ErrSecretNotFound, got %v", err)
		}
		if runner.called {
			t.Fatal("runner must not be called when TokenSecret is missing")
		}
	})

	t.Run("changed_harvested_token_updates_memory_store", func(t *testing.T) {
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "agy-oauth", []byte(initialTok)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}
		genBefore := store.Generation("agy-oauth")
		runner := &fakeRunner{
			res: sandbox.RunResult{
				Stdout:    successJSON,
				Harvested: map[string][]byte{tokenRel: []byte(refreshedTok)},
			},
		}
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		out, err := h.Execute(ctx, harness.InvocationRequest{
			Model:   harness.ResolvedModel{Alias: "auto", ID: "gemini-4-hydrogen-high"},
			Task:    "t",
			WorkDir: "/tmp/w",
			HomeDir: "/tmp/h",
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		seed, ok := runner.req.SeedFiles[tokenRel]
		if !ok || seed.Mode != 0o600 || string(seed.Content) != initialTok {
			t.Fatalf("seeded token = %+v (ok=%v), want mode 0600 and initial token", seed, ok)
		}
		if !slices.Contains(runner.req.HarvestFiles, tokenRel) || runner.req.HarvestMaxBytes != 65536 {
			t.Fatalf("HarvestFiles=%v HarvestMaxBytes=%d, want %q and 65536",
				runner.req.HarvestFiles, runner.req.HarvestMaxBytes, tokenRel)
		}
		if got, ok := store.Resolve(ctx, "agy-oauth"); !ok || string(got) != refreshedTok {
			t.Fatalf("store.Resolve after refresh = (%q, %v), want %q", string(got), ok, refreshedTok)
		}
		if store.Generation("agy-oauth") <= genBefore {
			t.Fatalf("expected Generation to increment from %d", genBefore)
		}
		if string(out.Harvested[tokenRel]) != refreshedTok {
			t.Fatalf("ReviewOutput.Harvested missing refreshed token: %+v", out.Harvested)
		}
	})

	t.Run("unchanged_harvested_token_skips_store_set", func(t *testing.T) {
		store := secret.NewMemoryStore()
		if err := store.Set(ctx, "agy-oauth", []byte(initialTok)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}
		genBefore := store.Generation("agy-oauth")
		runner := &fakeRunner{
			res: sandbox.RunResult{
				Stdout:    successJSON,
				Harvested: map[string][]byte{tokenRel: []byte(initialTok)},
			},
		}
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := h.Execute(ctx, harness.InvocationRequest{
			Model:   harness.ResolvedModel{Alias: "auto", ID: "gemini-4-hydrogen-high"},
			Task:    "t",
			WorkDir: "/tmp/w",
			HomeDir: "/tmp/h",
		}); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if store.Generation("agy-oauth") != genBefore {
			t.Fatalf("Generation changed from %d to %d despite identical token", genBefore, store.Generation("agy-oauth"))
		}
	})

	t.Run("vps_store_updates_overlay_and_warns_without_host_write", func(t *testing.T) {
		tokFile := filepath.Join(t.TempDir(), "agy.tok")
		if err := os.WriteFile(tokFile, []byte(initialTok+"\n"), 0o600); err != nil {
			t.Fatalf("write tokFile: %v", err)
		}
		var warnBuf bytes.Buffer
		vpsStore := secret.NewVPSStore(model.VPSConfig{Files: map[string]string{"agy-oauth": tokFile}}, &warnBuf)
		runner := &fakeRunner{
			res: sandbox.RunResult{
				Stdout:    successJSON,
				Harvested: map[string][]byte{tokenRel: []byte(refreshedTok)},
			},
		}
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, vpsStore, "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := h.Execute(ctx, harness.InvocationRequest{
			Model:   harness.ResolvedModel{Alias: "auto", ID: "gemini-4-hydrogen-high"},
			Task:    "t",
			WorkDir: "/tmp/w",
			HomeDir: "/tmp/h",
		}); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if got, ok := vpsStore.Resolve(ctx, "agy-oauth"); !ok || string(got) != refreshedTok {
			t.Fatalf("VPSStore overlay = (%q, %v), want %q", string(got), ok, refreshedTok)
		}
		if !strings.Contains(strings.ToLower(warnBuf.String()), "warning:") {
			t.Fatalf("expected VPS warning on Set, got %q", warnBuf.String())
		}
		diskData, err := os.ReadFile(tokFile)
		if err != nil || strings.TrimSpace(string(diskData)) != initialTok {
			t.Fatalf("host VPS file must remain unchanged, got %q (err=%v)", string(diskData), err)
		}
	})

	t.Run("harvested_token_written_back_when_ctx_canceled", func(t *testing.T) {
		store := secret.NewMemoryStore()
		_ = store.Set(ctx, "agy-oauth", []byte(initialTok))
		genBefore := store.Generation("agy-oauth")
		runCtx, cancel := context.WithCancel(context.Background())
		runner := &fakeRunner{onRun: cancel, err: context.Canceled, res: sandbox.RunResult{Harvested: map[string][]byte{tokenRel: []byte(refreshedTok)}}}
		h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, "", runner)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, _ = h.Execute(runCtx, harness.InvocationRequest{Model: harness.ResolvedModel{Alias: "auto", ID: "gemini-4-hydrogen-high"}, Task: "t", WorkDir: "/tmp/w", HomeDir: "/tmp/h"})
		if got, ok := store.Resolve(context.Background(), "agy-oauth"); runCtx.Err() == nil || !ok || string(got) != refreshedTok || store.Generation("agy-oauth") <= genBefore {
			t.Fatalf("harvested writeback on canceled ctx failed: ctxErr=%v got=(%q,%v) gen=%d>%d", runCtx.Err(), string(got), ok, store.Generation("agy-oauth"), genBefore)
		}
	})
}

func TestExecuteErrorsAndDeniedActions(t *testing.T) {
	ctx := context.Background()
	oauthSecret := "agy-scrub-oauth-" + strings.Repeat("N9", 8)
	yaTok := "ya" + "29." + strings.Repeat("Xy34_-", 5)

	cases := []struct {
		name             string
		res              sandbox.RunResult
		runErr           error
		wantAuth         bool
		wantModelInvalid bool
		wantQuota        bool
		wantRetryAfter   time.Duration
	}{
		{
			name:     "error_401_exit0",
			res:      sandbox.RunResult{Stdout: readAgyFixture(t, "error.json"), ExitCode: 0},
			wantAuth: true,
		},
		{
			name:     "error_401_exit1",
			res:      sandbox.RunResult{Stdout: readAgyFixture(t, "error.json"), ExitCode: 1},
			runErr:   errors.New("exit status 1"),
			wantAuth: true,
		},
		{
			name:             "error_404",
			res:              sandbox.RunResult{Stdout: []byte(`{"error":{"type":"NotFoundError","code":404,"message":"model not found"}}`), ExitCode: 1},
			runErr:           errors.New("exit status 1"),
			wantModelInvalid: true,
		},
		{
			name:             "error_unknown_model_text",
			res:              sandbox.RunResult{Stdout: []byte(`{"error":{"type":"InvalidArgument","code":400,"message":"unknown model gemini-9-vapor"}}`), ExitCode: 1},
			runErr:           errors.New("exit status 1"),
			wantModelInvalid: true,
		},
		{
			name:      "error_429_not_auth_fault",
			res:       sandbox.RunResult{Stdout: []byte(`{"error":{"type":"RateLimit","code":429,"message":"quota exceeded"}}`), ExitCode: 1},
			runErr:    errors.New("exit status 1"),
			wantQuota: true,
		},
		{
			name:           "error_429_resets_in",
			res:            sandbox.RunResult{Stdout: []byte(`{"error":{"type":"RateLimit","code":429,"message":"quota exceeded. Resets in 2h 30m"}}`), ExitCode: 1},
			runErr:         errors.New("exit status 1"),
			wantQuota:      true,
			wantRetryAfter: 2*time.Hour + 30*time.Minute,
		},
		{
			name: "denied_actions_objects_rejected",
			res: sandbox.RunResult{
				Stdout: []byte(`{"response":"**No findings.**\n","denied_actions":[{"action":"command(ls)"}],"stats":{"outputTokens":10}}`),
			},
		},
		{
			name: "denied_actions_strings_rejected",
			res: sandbox.RunResult{
				Stdout: []byte(`{"response":"**No findings.**\n","denied_actions":["write_file(foo)"],"stats":{"outputTokens":10}}`),
			},
		},
		{
			name: "empty_json_rejected",
			res:  sandbox.RunResult{Stdout: readAgyFixture(t, "empty.json")},
		},
		{
			name:   "transient_oauth_token_io_timeout_not_auth_fault",
			res:    sandbox.RunResult{Stderr: []byte("error reading antigravity-oauth-token: i/o timeout"), ExitCode: 1},
			runErr: errors.New("exit status 1"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := secret.NewMemoryStore()
			_ = store.Set(ctx, "agy-oauth", []byte(oauthSecret))
			res := tc.res
			res.Stderr = []byte(fmt.Sprintf("%s oauth=%s ya=%s", string(res.Stderr), oauthSecret, yaTok))
			runner := &fakeRunner{res: res, err: tc.runErr}
			h, err := agy.New(model.AuthProfile{Kind: "agy", TokenSecret: "agy-oauth"}, store, "", runner)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = h.Execute(ctx, harness.InvocationRequest{
				Model:   harness.ResolvedModel{Alias: "auto", ID: "gemini-4-hydrogen-high"},
				Task:    "t",
				WorkDir: "/tmp/w",
				HomeDir: "/tmp/h",
			})
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := errors.Is(err, model.ErrAuthFault); got != tc.wantAuth {
				t.Fatalf("errors.Is(err, ErrAuthFault) = %v, want %v (err=%v)", got, tc.wantAuth, err)
			}
			if got := errors.Is(err, model.ErrModelInvalid); got != tc.wantModelInvalid {
				t.Fatalf("errors.Is(err, ErrModelInvalid) = %v, want %v (err=%v)", got, tc.wantModelInvalid, err)
			}
			if got := errors.Is(err, model.ErrQuotaExhausted); got != tc.wantQuota {
				t.Fatalf("errors.Is(err, ErrQuotaExhausted) = %v, want %v (err=%v)", got, tc.wantQuota, err)
			}
			if tc.wantRetryAfter > 0 {
				var qe model.QuotaExhaustedError
				if !errors.As(err, &qe) {
					t.Fatalf("expected errors.As(err, QuotaExhaustedError), got %v", err)
				}
				if qe.RetryAfter != tc.wantRetryAfter {
					t.Fatalf("RetryAfter = %v, want %v", qe.RetryAfter, tc.wantRetryAfter)
				}
			}
			if strings.Contains(err.Error(), oauthSecret) || strings.Contains(err.Error(), yaTok) {
				t.Fatalf("error leaked secret: %q", err.Error())
			}
		})
	}
}

func TestExtractError(t *testing.T) {
	h, err := agy.New(model.AuthProfile{Kind: "agy"}, secret.NewMemoryStore(), "", nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if msg := h.ExtractError(readAgyFixture(t, "error.json"), nil); !strings.Contains(msg, "401") {
		t.Fatalf("ExtractError(401) = %q, want 401", msg)
	}
	if msg := h.ExtractError([]byte("invalid"), []byte("agy stderr boom\n")); !strings.Contains(msg, "agy stderr boom") {
		t.Fatalf("ExtractError(stderr) = %q, want agy stderr boom", msg)
	}
}
