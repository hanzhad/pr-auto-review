package upgrade

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type DrainOptions struct {
	ContainerName         string
	WasRunning, Force     bool
	Timeout, PollInterval time.Duration
}
type DrainActiveItem struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
}
type DrainResult struct {
	Skipped bool
	Waited  time.Duration
	Active  []DrainActiveItem
}

func DrainContainer(ctx context.Context, runner DockerRunner, opts DrainOptions) (DrainResult, error) {
	if !opts.WasRunning || opts.Force {
		return DrainResult{Skipped: true}, nil
	}
	start, deadline := time.Now(), time.Now().Add(cmp.Or(opts.Timeout, 10*time.Minute))
	interval := cmp.Or(opts.PollInterval, 2*time.Second)
	var lastActive []DrainActiveItem
	var lastErr error
	for {
		out, err := runner.Run(ctx, DockerCmd{Args: []string{"exec", opts.ContainerName, "auto-review", "status", "--json"}})
		if lastErr = err; err == nil {
			var env struct{ Active []DrainActiveItem }
			if lastErr = json.Unmarshal(out.Stdout, &env); lastErr == nil {
				lastActive = env.Active
				if len(env.Active) == 0 {
					return DrainResult{Waited: time.Since(start)}, nil
				}
			}
		}
		if !time.Now().Before(deadline) {
			msg := "drain timed out"
			if len(lastActive) > 0 {
				items := make([]string, len(lastActive))
				for i, it := range lastActive {
					items[i] = fmt.Sprintf("%s#%d", it.Repo, it.PR)
				}
				msg += " with active reviews: " + strings.Join(items, ", ")
			} else if lastErr != nil {
				msg += ": " + lastErr.Error()
			}
			return DrainResult{Waited: time.Since(start), Active: lastActive}, wrapErr(ErrDrainTimeout, msg, lastErr)
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return DrainResult{Waited: time.Since(start), Active: lastActive}, wrapErr(ErrDrainTimeout, "drain canceled", ctx.Err())
		case <-t.C:
		}
	}
}
