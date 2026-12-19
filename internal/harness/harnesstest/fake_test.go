package harnesstest_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/harnesstest"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestFakeHarnessContract(t *testing.T) {
	tok := "fake-harness-tok-" + "Sec99"

	harnesstest.RunContract(t, harnesstest.ContractConfig{
		Name:            "fake-harness",
		ExpectedAliases: []string{"fake"},
		DefaultModel:    "sonnet",
		InvalidModel:    "unknown-fake-model",
		NewAdapter: func(t *testing.T, r sandbox.Runner, store secret.Store) harness.Harness {
			if err := store.Set(context.Background(), "fake-tok", []byte(tok)); err != nil {
				t.Fatalf("store.Set: %v", err)
			}
			return &harnesstest.FakeHarness{
				HarnessName:     "fake-harness",
				AliasList:       []string{"fake"},
				SupportedModels: []string{"sonnet", "haiku"},
				Default:         "sonnet",
				TokenSecret:     "fake-tok",
				Store:           store,
				Runner:          r,
				Secrets:         []string{tok},
			}
		},
		SeedSuccess: func(s *harnesstest.StubRunner) {
			s.SetExec(sandbox.RunResult{
				Stdout: []byte(`{"type":"result","is_error":false,"result":"**No findings.** — clean\n","output_tokens":42,"total_cost_usd":0.01}`),
			}, nil)
		},
		SeedAuthFault: func(s *harnesstest.StubRunner) {
			s.SetExec(sandbox.RunResult{
				Stdout:   []byte(fmt.Sprintf(`{"type":"result","is_error":true,"api_error_status":401,"result":"unauthorized %s"}`, tok)),
				ExitCode: 1,
			}, fmt.Errorf("exit status 1"))
		},
		ExpectedExtraEnv:      []string{"FAKE_HARNESS_TOKEN=" + tok},
		ExpectedStripEnv:      []string{"GITHUB_TOKEN", "ANTHROPIC_API_KEY", "LINEAR_API_KEY"},
		ExpectedSeedFiles:     []string{"fake.json"},
		ExpectedHarvestFiles:  []string{"fake.tok"},
		ExpectedArgSubstrings: []string{"--model", "--output-format", "json"},
		SecretValues:          []string{tok},
		ExpectCost:            true,
	})
}
