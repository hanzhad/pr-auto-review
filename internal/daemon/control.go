package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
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
	if d.opts.ForgeFactory != nil {
		return d.opts.ForgeFactory(ctx, cfg, r, d.opts.Store)
	}
	if fa := cmp.Or(r.ForgeAuth, cfg.Defaults.ForgeAuth); cmp.Or(r.Forge, cfg.Defaults.Forge) == "github" && fa != "" {
		return github.New(cfg.Auth[fa], d.opts.Store, nil)
	}
	return nil, errors.New("no github forge_auth")
}

func (d *Daemon) rpcHealth(ctx context.Context) (map[string]any, error) {
	cfg, sc, forges := d.currentConfig(), harness.ScrubberOf(d.opts.Store), []map[string]any{}
	var sec []string
	for n, p := range cfg.Auth {
		for _, s := range []string{p.PrivateKeySecret, p.TokenSecret} {
			if s != "" && !slices.Contains(sec, s) {
				sec = append(sec, s)
			}
		}
		if p.Kind == "github-pat" || p.Kind == "github-app" {
			pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			fg, err := d.forgeFor(pCtx, cfg, model.RepoConfig{Forge: "github", ForgeAuth: n})
			var id model.Identity
			if err == nil {
				if err = fg.Health(pCtx, ""); err == nil {
					id, err = fg.WhoAmI(pCtx)
				}
			}
			cancel()
			forges = append(forges, map[string]any{"profile": n, "kind": p.Kind, "ok": err == nil, "login": id.Login, "error": scrubErr(sc, err)})
		}
	}
	st, err := d.opts.Store.Status(ctx, sec)
	return map[string]any{"ok": true, "mode": cfg.Secrets.Mode, "runtime_dir": d.opts.RuntimeDir, "secrets": st, "forges": forges}, err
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
	res := map[string]any{"ok": true, "repo": p.Repo, "pr": pr.Number, "head_sha": pr.HeadSHA, "reviewed": false, "verdict": "", "findings": 0, "stale": false, "review_sha": ""}
	for i := len(revs) - 1; i >= 0; i-- {
		rv := revs[i]
		if !strings.EqualFold(rv.Author, id.Login) || strings.EqualFold(rv.State, "DISMISSED") {
			continue
		}
		sha, verd, find := rv.CommitID, "clean", 0
		if mark, mErr := prompt.ParseMachineMark(rv.Body); mErr == nil {
			if mark.Verdict == string(model.VerdictMalformed) || (rv.CommitID != "" && mark.SHA != "" && mark.SHA != rv.CommitID) {
				continue
			}
			sha, verd, find = cmp.Or(rv.CommitID, mark.SHA), mark.Verdict, mark.Findings
		} else if !prompt.IsAutomatedReview(rv.Body) {
			continue
		} else if strings.EqualFold(rv.State, "REQUEST_CHANGES") || strings.EqualFold(rv.State, "CHANGES_REQUESTED") {
			verd = "findings"
		}
		if sha == pr.HeadSHA && sha != "" {
			res["reviewed"], res["verdict"], res["findings"], res["stale"], res["review_sha"] = true, verd, find, false, pr.HeadSHA
			return res, nil
		}
		if res["review_sha"] == "" && sha != "" {
			res["stale"], res["review_sha"] = true, sha
		}
	}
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
