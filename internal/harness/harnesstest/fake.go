package harnesstest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

// FakeHarness is an in-memory contract-verified harness.Harness fake.
type FakeHarness struct {
	mu              sync.Mutex
	HarnessName     string
	AliasList       []string
	SupportedModels []string
	Default         string
	TokenSecret     string
	Store           secret.Store
	Runner          sandbox.Runner
	Secrets         []string
	Out             harness.ReviewOutput
	Err             error
	ProbeErr        error
	OnExecute       func(harness.InvocationRequest)
	ExecCount       int
	LastReq         harness.InvocationRequest
}

type fakeEnvelope struct {
	Type           string  `json:"type"`
	IsError        bool    `json:"is_error"`
	APIErrorStatus *int    `json:"api_error_status"`
	Result         string  `json:"result"`
	TotalCostUSD   float64 `json:"total_cost_usd"`
	OutputTokens   int     `json:"output_tokens"`
}

func (f *FakeHarness) Name() string { return cmp.Or(f.HarnessName, "claude-code") }

func (f *FakeHarness) Aliases() []string {
	if len(f.AliasList) > 0 {
		return slices.Clone(f.AliasList)
	}
	return []string{"claude"}
}

func (f *FakeHarness) Models() []string {
	if len(f.SupportedModels) > 0 {
		return slices.Clone(f.SupportedModels)
	}
	return []string{"sonnet", "haiku"}
}

func (f *FakeHarness) DefaultModel() string { return cmp.Or(f.Default, "sonnet") }

func (f *FakeHarness) ResolveModel(raw string) (harness.ResolvedModel, error) {
	if raw == "" {
		raw = f.DefaultModel()
	}
	if err := harness.ValidateModelSyntax(raw); err != nil {
		return harness.ResolvedModel{}, fmt.Errorf("fake-harness: unsupported model %q: %w", raw, err)
	}
	return harness.ResolvedModel{Alias: raw, ID: raw}, nil
}

func (f *FakeHarness) Probe(ctx context.Context) error {
	if f.Runner != nil {
		res, err := f.Runner.Run(cmp.Or(ctx, context.Background()), sandbox.RunRequest{
			Binary: f.Name(), Args: []string{"--version"}, StripEnv: harness.CommonStripEnv,
		})
		if err != nil {
			return f.scrubErr(fmt.Errorf("%w (%s)", err, f.ExtractError(res.Stdout, res.Stderr)))
		}
		return nil
	}
	return f.scrubErr(f.ProbeErr)
}

func (f *FakeHarness) Execute(ctx context.Context, req harness.InvocationRequest) (harness.ReviewOutput, error) {
	f.mu.Lock()
	f.ExecCount++
	f.LastReq = req
	onExec, fErr, fOut, runner := f.OnExecute, f.Err, f.Out, f.Runner
	f.mu.Unlock()

	if onExec != nil {
		onExec(req)
	}
	if fErr != nil {
		return harness.ReviewOutput{}, f.scrubErr(fErr)
	}
	if runner == nil {
		return fOut, nil
	}
	var env fakeEnvelope
	res, _, err := harness.ExecuteJSON(ctx, f.Name(), f.Store, f.TokenSecret, runner, req, func(tok []byte) (harness.InvocationSpec, error) {
		var extra []string
		if len(tok) > 0 {
			extra = []string{"FAKE_HARNESS_TOKEN=" + string(tok)}
		}
		return harness.InvocationSpec{
			Binary: f.Name(), ExtraEnv: extra, StripEnv: harness.CommonStripEnv,
			Args:         []string{"-p", req.Task, "--model", cmp.Or(req.Model.ID, f.DefaultModel()), "--output-format", "json"},
			SeedFiles:    map[string]harness.SeedFile{"fake.json": {RelPath: "fake.json", Content: []byte("{}"), Mode: 0o600}},
			HarvestFiles: []string{"fake.tok"},
		}, nil
	}, &env, func(parsed bool, stdout, stderr []byte, _ error) error {
		if !parsed || env.APIErrorStatus == nil {
			return nil
		}
		detail := f.ExtractError(stdout, stderr)
		switch *env.APIErrorStatus {
		case 401:
			return fmt.Errorf("%w: %s", model.ErrAuthFault, detail)
		case 404:
			return fmt.Errorf("%w: %s", model.ErrModelInvalid, detail)
		case 429:
			return model.QuotaExhaustedError{RetryAfter: harness.ParseRetryAfter(env.Result), Message: detail}
		}
		return nil
	}, f.ExtractError)
	if err != nil {
		return harness.ReviewOutput{}, err
	}
	if env.IsError || strings.TrimSpace(env.Result) == "" || env.OutputTokens < 1 {
		return harness.ReviewOutput{}, fmt.Errorf("fake-harness: invalid output (%s)", f.ExtractError(res.Stdout, res.Stderr))
	}
	return harness.ReviewOutput{RawResult: env.Result, OutputTokens: env.OutputTokens, CostUSD: env.TotalCostUSD, Harvested: res.Harvested}, nil
}

func (*FakeHarness) ParseVerdict(text string) model.Verdict { return harness.ParseVerdict(text) }

func (f *FakeHarness) ExtractError(stdout, stderr []byte) string {
	sc := f.scrubber()
	var env fakeEnvelope
	if len(stdout) > 0 && json.Unmarshal(stdout, &env) == nil && (env.IsError || env.APIErrorStatus != nil) {
		if env.APIErrorStatus != nil {
			return sc.Scrub(fmt.Sprintf("status %d: %s", *env.APIErrorStatus, strings.TrimSpace(env.Result)))
		}
		if msg := strings.TrimSpace(env.Result); msg != "" {
			return sc.Scrub(msg)
		}
	}
	return harness.PlainError(sc, stdout, stderr)
}

func (f *FakeHarness) scrubber() *secret.Scrubber {
	sc := harness.ScrubberOf(f.Store)
	for _, s := range f.Secrets {
		if s != "" {
			sc.Add([]byte(s))
		}
	}
	return sc
}

func (f *FakeHarness) scrubErr(err error) error {
	if err == nil {
		return nil
	}
	msg := f.scrubber().Scrub(err.Error())
	if errors.Is(err, model.ErrAuthFault) {
		return fmt.Errorf("%w: %s", model.ErrAuthFault, msg)
	}
	if errors.Is(err, model.ErrModelInvalid) {
		return fmt.Errorf("%w: %s", model.ErrModelInvalid, msg)
	}
	var qe model.QuotaExhaustedError
	if errors.As(err, &qe) {
		return model.QuotaExhaustedError{RetryAfter: qe.RetryAfter, Message: f.scrubber().Scrub(qe.Message)}
	}
	var qep *model.QuotaExhaustedError
	if errors.As(err, &qep) && qep != nil {
		return model.QuotaExhaustedError{RetryAfter: qep.RetryAfter, Message: f.scrubber().Scrub(qep.Message)}
	}
	return errors.New(msg)
}
