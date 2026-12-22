package harnesstest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

// StubRunner routes sandbox.Run calls between --version probes and review executions.
type StubRunner struct {
	mu         sync.Mutex
	ProbeRes   sandbox.RunResult
	ProbeErr   error
	ExecRes    sandbox.RunResult
	ExecErr    error
	ProbeCalls int
	ExecCalls  int
	ProbeReqs  []sandbox.RunRequest
	Requests   []sandbox.RunRequest
}

func (s *StubRunner) SetProbe(res sandbox.RunResult, err error) {
	s.mu.Lock()
	s.ProbeRes, s.ProbeErr = res, err
	s.mu.Unlock()
}

func (s *StubRunner) SetExec(res sandbox.RunResult, err error) {
	s.mu.Lock()
	s.ExecRes, s.ExecErr = res, err
	s.mu.Unlock()
}

func (s *StubRunner) LastExec() (sandbox.RunRequest, sandbox.RunResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Requests) == 0 {
		return sandbox.RunRequest{}, sandbox.RunResult{}, false
	}
	return s.Requests[len(s.Requests)-1], s.ExecRes, true
}

func (s *StubRunner) Run(_ context.Context, req sandbox.RunRequest) (sandbox.RunResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(req.Args, "--version") {
		s.ProbeCalls++
		s.ProbeReqs = append(s.ProbeReqs, req)
		return s.ProbeRes, s.ProbeErr
	}
	s.ExecCalls++
	s.Requests = append(s.Requests, req)
	return s.ExecRes, s.ExecErr
}

// ContractConfig configures RunContract for a harness.Harness implementation.
type ContractConfig struct {
	Name                  string
	ExpectedAliases       []string
	DefaultModel          string
	InvalidModel          string
	NewAdapter            func(*testing.T, sandbox.Runner, secret.Store) harness.Harness
	SeedSuccess           func(*StubRunner)
	SeedAuthFault         func(*StubRunner)
	ExpectedExtraEnv      []string
	ExpectedStripEnv      []string
	ExpectedSeedFiles     []string
	ExpectedHarvestFiles  []string
	ExpectedArgSubstrings []string
	SecretValues          []string
	ExpectCost            bool
}

// RunContract executes the shared behavioral contract suite against a harness.Harness adapter.
func RunContract(t *testing.T, cfg ContractConfig) {
	t.Helper()
	if cfg.Name == "" || cfg.NewAdapter == nil || cfg.SeedSuccess == nil || cfg.SeedAuthFault == nil {
		t.Fatalf("invalid ContractConfig for %q", cfg.Name)
	}
	ctx := context.Background()
	stub := &StubRunner{}
	store := secret.NewMemoryStore()
	h := cfg.NewAdapter(t, stub, store)

	t.Run("metadata", func(t *testing.T) {
		aliases, models, def := h.Aliases(), h.Models(), h.DefaultModel()
		if h.Name() != cfg.Name || len(aliases) == 0 || len(models) == 0 || def == "" {
			t.Fatalf("invalid metadata: name=%q aliases=%v models=%v def=%q", h.Name(), aliases, models, def)
		}
		for _, a := range cfg.ExpectedAliases {
			if !slices.Contains(aliases, a) {
				t.Fatalf("Aliases() = %v, missing %q", aliases, a)
			}
		}
		if cfg.DefaultModel != "" && def != cfg.DefaultModel {
			t.Fatalf("DefaultModel() = %q, want %q", def, cfg.DefaultModel)
		}
		if !slices.Contains(models, def) {
			t.Fatalf("Models() %v missing DefaultModel %q", models, def)
		}
	})

	t.Run("resolve-model", func(t *testing.T) {
		rm, err := h.ResolveModel("")
		if err != nil || rm.Alias == "" || rm.ID == "" {
			t.Fatalf("ResolveModel(\"\") = %+v, err=%v", rm, err)
		}
		defRM, err := h.ResolveModel(h.DefaultModel())
		if err != nil || rm.ID != defRM.ID {
			t.Fatalf("ResolveModel(\"\").ID = %q, DefaultModel().ID = %q (err=%v)", rm.ID, defRM.ID, err)
		}
		if _, err := h.ResolveModel(cmp.Or(cfg.InvalidModel, "--bad-flag")); err == nil {
			t.Fatal("ResolveModel(invalid) expected error")
		}
		const futureModel = "custom-future-model-v1"
		futureRM, err := h.ResolveModel(futureModel)
		if err != nil {
			t.Fatalf("ResolveModel(%q) expected pass-through, got error: %v", futureModel, err)
		}
		if futureRM.ID != futureModel {
			t.Fatalf("ResolveModel(%q).ID = %q, want %q", futureModel, futureRM.ID, futureModel)
		}
	})

	t.Run("probe-env-and-scrub", func(t *testing.T) {
		for _, kv := range []struct{ k, v string }{
			{"GITHUB_TOKEN", "leak-gh-probe"},
			{"ANTHROPIC_API_KEY", "leak-anth-probe"},
			{"LINEAR_API_KEY", "leak-lin-probe"},
		} {
			t.Setenv(kv.k, kv.v)
		}
		binDir := t.TempDir()
		capFile := filepath.Join(binDir, "probe.cap")
		modeFile := filepath.Join(binDir, "probe.fail")
		shimNames := slices.Clone(cfg.ExpectedAliases)
		shimNames = append(shimNames, cfg.Name, "claude", "agy")
		writeProbeShims(t, binDir, capFile, modeFile, shimNames)
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		stub.SetProbe(sandbox.RunResult{Stdout: []byte("stub 1.0.0")}, nil)
		if err := h.Probe(ctx); err != nil {
			t.Fatalf("Probe(ok): %v", err)
		}
		if raw, err := os.ReadFile(capFile); err == nil {
			txt := string(raw)
			for _, want := range []string{"ARGS=--version", "GITHUB_TOKEN=UNSET", "ANTHROPIC_API_KEY=UNSET", "LINEAR_API_KEY=UNSET"} {
				if !strings.Contains(txt, want) {
					t.Fatalf("probe capture missing %q:\n%s", want, txt)
				}
			}
		} else if len(stub.ProbeReqs) > 0 {
			for _, k := range []string{"GITHUB_TOKEN", "ANTHROPIC_API_KEY", "LINEAR_API_KEY"} {
				if !slices.Contains(stub.ProbeReqs[0].StripEnv, k) {
					t.Fatalf("probe StripEnv %v missing %q", stub.ProbeReqs[0].StripEnv, k)
				}
			}
		} else {
			t.Fatal("Probe neither executed PATH shim nor StubRunner")
		}

		leak := cmp.Or(strings.Join(cfg.SecretValues, " "), "probe-secret-leak")
		if err := os.WriteFile(modeFile, []byte(leak), 0o600); err != nil {
			t.Fatalf("write modeFile: %v", err)
		}
		stub.SetProbe(sandbox.RunResult{Stderr: []byte(leak)}, fmt.Errorf("probe failed: %s", leak))
		AssertScrubbed(t, h.Probe(ctx), cfg.SecretValues...)
		_ = os.Remove(modeFile)
		stub.SetProbe(sandbox.RunResult{}, nil)
	})

	t.Run("execute-and-request-capture", func(t *testing.T) {
		cfg.SeedSuccess(stub)
		rm, err := h.ResolveModel("")
		if err != nil {
			t.Fatalf("ResolveModel(\"\"): %v", err)
		}
		req := harness.InvocationRequest{
			Model: rm, Task: "Review PR #7", Guidance: "Read-only guidance",
			WorkDir: "/tmp/work-contract", HomeDir: "/tmp/home-contract", RuntimeDir: "/tmp/rt-contract",
		}
		out, err := h.Execute(ctx, req)
		if err != nil {
			t.Fatalf("Execute(success): %v", err)
		}
		if out.RawResult == "" || out.OutputTokens < 1 || (cfg.ExpectCost && out.CostUSD <= 0) {
			t.Fatalf("unexpected ReviewOutput: %+v", out)
		}
		captured, _, ok := stub.LastExec()
		if !ok || captured.WorkDir != req.WorkDir || captured.MaterialDir != req.WorkDir || captured.HomeDir != req.HomeDir || captured.RuntimeDir != req.RuntimeDir {
			t.Fatalf("captured RunRequest dirs mismatch (ok=%v): %+v", ok, captured)
		}
		for _, want := range cfg.ExpectedExtraEnv {
			if !slices.Contains(captured.ExtraEnv, want) {
				t.Fatalf("ExtraEnv %v missing %q", captured.ExtraEnv, want)
			}
		}
		for _, want := range cfg.ExpectedStripEnv {
			if !slices.Contains(captured.StripEnv, want) {
				t.Fatalf("StripEnv %v missing %q", captured.StripEnv, want)
			}
		}
		for _, want := range cfg.ExpectedSeedFiles {
			if _, exists := captured.SeedFiles[want]; !exists {
				t.Fatalf("SeedFiles missing %q", want)
			}
		}
		for _, want := range cfg.ExpectedHarvestFiles {
			if !slices.Contains(captured.HarvestFiles, want) {
				t.Fatalf("HarvestFiles %v missing %q", captured.HarvestFiles, want)
			}
		}
		joinedArgs := strings.Join(captured.Args, "\x00")
		for _, sub := range append(slices.Clone(cfg.ExpectedArgSubstrings), rm.ID) {
			if !strings.Contains(joinedArgs, sub) {
				t.Fatalf("Args %v missing %q", captured.Args, sub)
			}
		}
	})

	t.Run("parse-verdict-all-kinds", func(t *testing.T) {
		for _, tc := range []struct {
			text     string
			kind     model.VerdictKind
			findings int
		}{
			{"**No findings.** — clean\n", model.VerdictClean, 0},
			{"**2 findings.** — two issues\n", model.VerdictFindings, 2},
			{"**Skipped — low-risk paths only.**\n", model.VerdictSkippedLowRisk, 0},
			{"**Skipped — generated files only.**\n", model.VerdictSkippedGenerated, 0},
			{"unstructured prose\n", model.VerdictMalformed, 0},
		} {
			got := h.ParseVerdict(tc.text)
			if got.Kind != tc.kind || got.Findings != tc.findings {
				t.Fatalf("ParseVerdict(%q) = %+v, want kind=%q findings=%d", tc.text, got, tc.kind, tc.findings)
			}
		}
	})

	t.Run("auth-fault-and-extract-error-parity", func(t *testing.T) {
		cfg.SeedAuthFault(stub)
		rm, _ := h.ResolveModel("")
		_, err := h.Execute(ctx, harness.InvocationRequest{
			Model: rm, Task: "Review PR #7", WorkDir: "/tmp/w", HomeDir: "/tmp/h", RuntimeDir: "/tmp/rt",
		})
		if !errors.Is(err, model.ErrAuthFault) {
			t.Fatalf("expected ErrAuthFault, got %v", err)
		}
		AssertScrubbed(t, err, cfg.SecretValues...)
		_, res, _ := stub.LastExec()
		ext := h.ExtractError(res.Stdout, res.Stderr)
		if ext == "" || !strings.Contains(err.Error(), ext) {
			t.Fatalf("ExtractError parity mismatch: ext=%q err=%q", ext, err.Error())
		}
		assertTextScrubbed(t, ext, cfg.SecretValues...)
	})
}

// AssertScrubbed verifies err is non-nil and contains none of secrets.
func AssertScrubbed(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	assertTextScrubbed(t, err.Error(), secrets...)
}

func assertTextScrubbed(t *testing.T, msg string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		if sec != "" && strings.Contains(msg, sec) {
			t.Fatalf("output leaked secret: %s", msg)
		}
	}
}

func writeProbeShims(t *testing.T, dir, capFile, modeFile string, names []string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
  cat %q >&2
  exit 1
fi
{
  printf 'ENV_OK=1\nARGS=%%s\n' "$*"
  printf 'GITHUB_TOKEN=%%s\n' "${GITHUB_TOKEN-UNSET}"
  printf 'ANTHROPIC_API_KEY=%%s\n' "${ANTHROPIC_API_KEY-UNSET}"
  printf 'LINEAR_API_KEY=%%s\n' "${LINEAR_API_KEY-UNSET}"
} > %q
printf 'stub 1.0.0\n'
`, modeFile, modeFile, capFile)
	for _, name := range names {
		if name == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatalf("write probe shim %s: %v", p, err)
		}
	}
}
