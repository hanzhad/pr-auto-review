package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type ResolvedModel struct{ Alias, ID, Effort string }
type InvocationRequest struct {
	Model                                        ResolvedModel
	Task, Guidance, WorkDir, HomeDir, RuntimeDir string
}
type SeedFile = sandbox.SeedFile
type InvocationSpec struct {
	Binary                   string
	Args, ExtraEnv, StripEnv []string
	SeedFiles                map[string]SeedFile
	HarvestFiles             []string
	HarvestMaxBytes          int64
}
type ReviewOutput struct {
	RawResult    string
	OutputTokens int
	CostUSD      float64
	Harvested    map[string][]byte
}
type Harness interface {
	Name() string
	Aliases() []string
	Models() []string
	DefaultModel() string
	ResolveModel(raw string) (ResolvedModel, error)
	Probe(ctx context.Context) error
	Execute(ctx context.Context, req InvocationRequest) (ReviewOutput, error)
	ParseVerdict(reviewText string) model.Verdict
	ExtractError(stdout, stderr []byte) string
}

var (
	CommonStripEnv               = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "LINEAR_API_KEY"}
	findingsVerdictRe            = regexp.MustCompile(`^\*\*(\d+)\s+findings?\.\*\*`)
	nonBlockingFindingsVerdictRe = regexp.MustCompile(`^\*\*(\d+)\s+non-blocking\s+findings?\.\*\*`)
)

func ParseVerdict(reviewText string) model.Verdict {
	for _, raw := range strings.Split(reviewText, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if strings.HasPrefix(line, "**No findings.**") {
			return model.Verdict{Kind: model.VerdictClean, Summary: line}
		} else if strings.HasPrefix(line, "**Skipped") && strings.Contains(low, "low-risk") {
			return model.Verdict{Kind: model.VerdictSkippedLowRisk, Summary: line}
		} else if strings.HasPrefix(line, "**Skipped") && strings.Contains(low, "generated") {
			return model.Verdict{Kind: model.VerdictSkippedGenerated, Summary: line}
		} else if m := nonBlockingFindingsVerdictRe.FindStringSubmatch(line); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return model.Verdict{Kind: model.VerdictFindings, Findings: n, NonBlocking: true, Summary: line}
			}
		} else if m := findingsVerdictRe.FindStringSubmatch(line); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return model.Verdict{Kind: model.VerdictFindings, Findings: n, Summary: line}
			}
		}
		break
	}
	return model.Verdict{Kind: model.VerdictMalformed}
}

func ScrubberOf(store secret.Store) *secret.Scrubber {
	if store != nil && store.Scrubber() != nil {
		return store.Scrubber()
	}
	return secret.NewScrubber()
}

func SelectRunner(runners []sandbox.Runner) sandbox.Runner {
	if len(runners) > 0 && runners[0] != nil {
		return runners[0]
	}
	return sandbox.RunnerFunc(sandbox.Run)
}

type scErr struct {
	m string
	e error
}

func (e *scErr) Error() string { return e.m }
func (e *scErr) Unwrap() error { return e.e }

func ExecuteJSON(ctx context.Context, name string, store secret.Store, tokenSecret string, runner sandbox.Runner, req InvocationRequest, build func([]byte) (InvocationSpec, error), envOut any, isFault func() bool, extract func([]byte, []byte) string) (sandbox.RunResult, []byte, error) {
	if ctx = cmp.Or(ctx, context.Background()); ctx.Err() != nil {
		return sandbox.RunResult{}, nil, ctx.Err()
	}
	sc := ScrubberOf(store)
	var tok []byte
	if tokenSecret != "" {
		if store != nil {
			tok, _ = store.Resolve(ctx, tokenSecret)
		}
		if len(tok) == 0 {
			return sandbox.RunResult{}, nil, fmt.Errorf("%s: secret %q: %w", name, tokenSecret, model.ErrSecretNotFound)
		}
		sc.Add(tok)
	}
	spec, err := build(tok)
	if err != nil {
		return sandbox.RunResult{}, tok, err
	}
	res, runErr := runner.Run(ctx, sandbox.RunRequest{WorkDir: req.WorkDir, MaterialDir: req.WorkDir, HomeDir: req.HomeDir, RuntimeDir: req.RuntimeDir, Binary: spec.Binary, Args: spec.Args, ExtraEnv: spec.ExtraEnv, StripEnv: spec.StripEnv, SeedFiles: spec.SeedFiles, HarvestFiles: spec.HarvestFiles, HarvestMaxBytes: spec.HarvestMaxBytes})
	uErr := json.Unmarshal(res.Stdout, envOut)
	if uErr == nil && isFault() {
		return res, tok, fmt.Errorf("%w: %s", model.ErrAuthFault, extract(res.Stdout, res.Stderr))
	} else if runErr != nil {
		return res, tok, &scErr{m: fmt.Sprintf("%s: %s (%s)", name, sc.Scrub(runErr.Error()), extract(res.Stdout, res.Stderr)), e: runErr}
	} else if uErr != nil {
		return res, tok, fmt.Errorf("%s: invalid output (%s)", name, extract(res.Stdout, res.Stderr))
	}
	return res, tok, nil
}

func PlainError(sc *secret.Scrubber, stdout, stderr []byte) string {
	return cmp.Or(sc, secret.NewScrubber()).Scrub(cmp.Or(strings.TrimSpace(string(stderr)), strings.TrimSpace(string(stdout))))
}
