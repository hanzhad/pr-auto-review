package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	assets "github.com/hanzhad/pr-auto-review"
	"github.com/hanzhad/pr-auto-review/internal/diff"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
)

func CheckPeerUID(peerUID, expectedUID int) error {
	if peerUID < 0 || expectedUID < 0 || peerUID != expectedUID {
		return fmt.Errorf("peer uid %d != %d", peerUID, expectedUID)
	}
	return nil
}

var errBadParams = &RPCError{Code: -32602, Message: "invalid params"}

func (d *Daemon) serveConn(ctx context.Context, conn net.Conn, wg *sync.WaitGroup) {
	defer func() { d.conns.Delete(conn); _ = conn.Close(); wg.Done() }()
	if verifyPeerCred(conn) != nil {
		return
	}
	dec, enc, wMu, cWG := json.NewDecoder(conn), json.NewEncoder(conn), sync.Mutex{}, sync.WaitGroup{}
	for {
		var req struct {
			ID     int64
			Method string
			Params json.RawMessage
		}
		if dec.Decode(&req) != nil {
			break
		}
		wg.Add(1)
		cWG.Add(1)
		go func() {
			defer func() { cWG.Done(); wg.Done() }()
			res, err := d.handle(ctx, req.Method, req.Params)
			sc := harness.ScrubberOf(d.opts.Store)
			msg := rpcMsg{JSONRPC: "2.0", ID: req.ID}
			if err != nil {
				var re *RPCError
				if !errors.As(err, &re) {
					re = &RPCError{Code: -32000, Message: err.Error()}
				}
				msg.Error = &RPCError{Code: re.Code, Message: sc.Scrub(re.Message)}
			} else if raw, mErr := json.Marshal(res); mErr != nil {
				msg.Error = &RPCError{Code: -32603, Message: sc.Scrub(mErr.Error())}
			} else {
				msg.Result = raw
			}
			wMu.Lock()
			_ = enc.Encode(msg)
			wMu.Unlock()
		}()
	}
	cWG.Wait()
}

func (d *Daemon) handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "tick.run":
		var p struct {
			Wait *bool `json:"wait"`
		}
		if len(params) > 0 && string(bytes.TrimSpace(params)) != "null" && json.Unmarshal(params, &p) != nil {
			return nil, errBadParams
		}
		if p.Wait != nil && !*p.Wait {
			d.rpcWG.Add(1)
			go func() {
				defer d.rpcWG.Done()
				_, _ = d.RunTick(ctx)
			}()
			return map[string]any{"triggered": true}, nil
		}
		return d.RunTick(ctx)
	case "status.get":
		return scheduler.ReadStatus(d.opts.RuntimeDir)
	case "health.get":
		return d.rpcHealth(ctx)
	case "probe.run":
		_, pErr := prompt.Render("guidance", prompt.Options{Sentinel: prompt.Sentinel, PR: "1", DiffPath: "pr.diff", MetaPath: "pr.md"})
		_, drop := diff.StripGenerated("diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n+x\n", nil)
		cr, cErr := gitops.EnsureCloneRoot(d.opts.CloneRoot)
		pr, sErr := sandbox.ProbeWith(ctx, sandbox.ProbeOptions{MaterialRoot: d.opts.MaterialRoot})
		if strings.TrimSpace(string(assets.SandboxProfile)) == "" || len(drop) != 1 || cmp.Or(pErr, cErr, sErr) != nil {
			return nil, cmp.Or(pErr, cErr, sErr, errors.New("probe failed"))
		}
		return map[string]any{"ok": pr.SandboxOK, "clone_root": cr, "material_root": pr.MaterialRoot, "sandbox_ok": pr.SandboxOK, "sandbox_mode": pr.Mode}, nil
	case "check.run":
		d.tickMu.Lock()
		defer d.tickMu.Unlock()
		return d.rpcCheck(ctx, params)
	case "repo.verify":
		return d.rpcRepoVerify(ctx, params)
	case "logs.tail":
		var p struct{ Lines int }
		if len(params) > 0 && json.Unmarshal(params, &p) != nil {
			return nil, errBadParams
		}
		lines, err := d.log.Tail(min(max(cmp.Or(p.Lines, 50), 0), 500))
		for i, sc := 0, harness.ScrubberOf(d.opts.Store); i < len(lines); i++ {
			lines[i] = sc.Scrub(lines[i])
		}
		return map[string]any{"lines": lines}, err
	case "secret.set":
		var p struct{ Name, Value string }
		if json.Unmarshal(params, &p) != nil || p.Name == "" || p.Value == "" {
			return nil, errBadParams
		}
		return map[string]any{"ok": true, "name": p.Name}, d.SetSecret(ctx, p.Name, []byte(p.Value))
	case "secret.import":
		var p struct{ Items map[string]string }
		if json.Unmarshal(params, &p) != nil || len(p.Items) == 0 {
			return nil, errBadParams
		}
		items := make(map[string][]byte, len(p.Items))
		for k, v := range p.Items {
			items[k] = []byte(v)
		}
		return map[string]any{"ok": true, "count": len(items)}, d.ImportSecrets(ctx, items)
	case "secret.status":
		var p struct{ Names []string }
		if len(params) > 0 && json.Unmarshal(params, &p) != nil {
			return nil, errBadParams
		}
		st, err := d.opts.Store.Status(ctx, p.Names)
		return map[string]any{"secrets": st}, err
	default:
		return nil, &RPCError{Code: -32601, Message: fmt.Sprintf("method %q not found", method)}
	}
}

func (d *Daemon) forgeFor(ctx context.Context, cfg model.Config, r model.RepoConfig) (forge.Forge, error) {
	st := d.schedStore()
	if d.opts.ForgeFactory != nil {
		return d.opts.ForgeFactory(ctx, cfg, r, st)
	}
	if fa := cmp.Or(r.ForgeAuth, cfg.Defaults.ForgeAuth); cmp.Or(r.Forge, cfg.Defaults.Forge) == "github" && fa != "" {
		return github.New(cfg.Auth[fa], st, nil)
	}
	return nil, errors.New("no github forge_auth")
}

func (d *Daemon) rpcHealth(ctx context.Context) (HealthPayload, error) {
	cfg := d.currentConfig()
	return EvaluateHealth(ctx, cfg, cfg.Secrets.Mode, d.opts.RuntimeDir, d.opts.Store, d.forgeFor)
}

type CheckResult struct {
	OK          bool   `json:"ok"`
	Repo        string `json:"repo"`
	PR          int    `json:"pr"`
	HeadSHA     string `json:"head_sha"`
	Reviewed    bool   `json:"reviewed"`
	Verdict     string `json:"verdict"`
	Findings    int    `json:"findings"`
	NonBlocking bool   `json:"non_blocking"`
	Stale       bool   `json:"stale"`
	ReviewSHA   string `json:"review_sha"`
}

func CheckExitCode(res CheckResult) int {
	if !res.Reviewed {
		return 4
	}
	if res.Verdict == string(model.VerdictFindings) && !res.NonBlocking {
		return 3
	}
	return 0
}

func EvaluateCheck(repo string, pr model.PullRequest, login string, reviews []model.Review) (CheckResult, int) {
	res, staleSHA := CheckResult{OK: true, Repo: repo, PR: pr.Number, HeadSHA: pr.HeadSHA}, ""
	for i := len(reviews) - 1; i >= 0; i-- {
		rv := reviews[i]
		if !strings.EqualFold(rv.Author, login) || strings.EqualFold(rv.State, "DISMISSED") || !prompt.IsAutomatedReview(rv.Body) {
			continue
		}
		if rv.CommitID == "" {
			continue
		}
		if rv.CommitID == pr.HeadSHA {
			verdict, findings, nonBlocking := parseReviewVerdict(rv)
			res.Reviewed, res.Verdict, res.Findings, res.NonBlocking, res.ReviewSHA = true, verdict, findings, nonBlocking, pr.HeadSHA
			return res, CheckExitCode(res)
		}
		if staleSHA == "" {
			staleSHA = rv.CommitID
		}
	}
	if staleSHA != "" {
		res.Stale, res.ReviewSHA = true, staleSHA
	}
	return res, CheckExitCode(res)
}

func parseReviewVerdict(rv model.Review) (string, int, bool) {
	v := harness.ParseVerdict(rv.Body)
	switch v.Kind {
	case model.VerdictClean, model.VerdictSkippedLowRisk, model.VerdictSkippedGenerated:
		return "clean", 0, false
	case model.VerdictFindings:
		return string(model.VerdictFindings), v.Findings, v.NonBlocking
	default:
		if strings.EqualFold(rv.State, "REQUEST_CHANGES") || strings.EqualFold(rv.State, "CHANGES_REQUESTED") {
			return string(model.VerdictFindings), 0, false
		}
		return "clean", 0, false
	}
}

func (d *Daemon) rpcCheck(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Repo string
		PR   int
	}
	if json.Unmarshal(raw, &p) != nil || p.PR <= 0 {
		return nil, errBadParams
	}
	if _, _, err := gitops.ValidateRepoSlug(p.Repo); err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	cfg, rc := d.repoForSlug(p.Repo)
	fg, err := d.forgeFor(ctx, cfg, rc)
	if err != nil {
		return nil, err
	}
	cCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id, err := fg.WhoAmI(cCtx)
	var pr model.PullRequest
	var revs []model.Review
	if err == nil {
		if pr, err = fg.GetPR(cCtx, p.Repo, p.PR); err == nil {
			revs, err = fg.ListReviews(cCtx, p.Repo, p.PR)
		}
	}
	if err != nil {
		return nil, err
	}
	res, _ := EvaluateCheck(p.Repo, pr, id.Login, revs)
	return res, nil
}

func (d *Daemon) rpcRepoVerify(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct{ Repo, Forge, ForgeAuth string }
	if json.Unmarshal(raw, &p) != nil {
		return nil, errBadParams
	}
	owner, name, err := gitops.ValidateRepoSlug(p.Repo)
	if err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	cloneRoot, err := gitops.EnsureCloneRoot(d.opts.CloneRoot)
	if err != nil {
		return nil, err
	}
	if dir := filepath.Join(cloneRoot, owner, name); func() error { _, e := os.Lstat(dir); return e }() == nil {
		if err = cmp.Or(gitops.ScrubCredentials(dir), gitops.WorktreePrune(ctx, dir)); err != nil {
			return nil, err
		}
	}
	cfg, rc := d.repoForSlug(p.Repo)
	rc.Forge, rc.ForgeAuth = cmp.Or(p.Forge, rc.Forge), cmp.Or(p.ForgeAuth, rc.ForgeAuth)
	if d.opts.ForgeFactory != nil || cmp.Or(rc.ForgeAuth, cfg.Defaults.ForgeAuth) != "" {
		if fg, err := d.forgeFor(ctx, cfg, rc); err != nil || fg.Health(ctx, p.Repo) != nil {
			return nil, cmp.Or(err, errors.New("forge health failed"))
		}
	}
	return map[string]any{"ok": true, "repo": p.Repo}, nil
}

func (d *Daemon) repoForSlug(repo string) (model.Config, model.RepoConfig) {
	cfg := d.currentConfig()
	for _, r := range cfg.Repos {
		if strings.EqualFold(r.Repo, repo) {
			return cfg, r
		}
	}
	return cfg, model.RepoConfig{Repo: repo}
}
