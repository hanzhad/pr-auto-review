package mcp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/factory"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type Options struct {
	Stdin                           io.Reader
	Stdout, Stderr                  io.Writer
	ConfigPath, RuntimeDir, Version string
	ConfigExplicit, VPSMode         bool
	TickWaitMax                     time.Duration
}
type Server struct {
	opts    Options
	writeMu sync.Mutex
}
type rpcReq struct {
	JSONRPC, Method string
	ID, Params      json.RawMessage
}
type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}
type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}
type toolSpec struct {
	name, desc string
	ro, req    bool
	fields     map[string]byte
}
type toolResult struct {
	Content           []map[string]string `json:"content"`
	StructuredContent map[string]any      `json:"structuredContent"`
	IsError           bool                `json:"isError"`
}

var catalog = []toolSpec{
	{"auto_review_status", "Read daemon phase, active reviews, and recent results.", true, false, map[string]byte{}},
	{"auto_review_list", "List registered repositories and pause states.", true, false, map[string]byte{}},
	{"auto_review_health", "Check runtime directory, secret readiness, and adapter health.", true, false, map[string]byte{}},
	{"auto_review_logs", "Tail scrubbed daemon log lines (1 to 200).", true, false, map[string]byte{"lines": 'i'}},
	{"auto_review_repo_add", "Register or update a repository in config.yaml.", false, true, map[string]byte{"repo": 's', "model": 's', "forge": 's', "forge_auth": 's', "tracker": 's', "tracker_auth": 's', "harness": 's', "harness_auth": 's', "all": 'b', "self_review": 'b', "skip_bots": 'b', "update": 'b', "no_verify": 'b'}},
	{"auto_review_repo_pause", "Pause automated reviews for a registered repository.", false, true, map[string]byte{"repo": 's', "reason": 's'}},
	{"auto_review_repo_resume", "Resume automated reviews for a paused repository.", false, true, map[string]byte{"repo": 's'}},
	{"auto_review_tick", "Trigger a review tick with optional bounded wait.", false, false, map[string]byte{"repo": 's', "wait": 'b'}},
}

func New(opts Options) *Server {
	opts.Stdin, opts.Stdout, opts.Stderr = cmp.Or[io.Reader](opts.Stdin, os.Stdin), cmp.Or[io.Writer](opts.Stdout, os.Stdout), cmp.Or[io.Writer](opts.Stderr, os.Stderr)
	if opts.TickWaitMax <= 0 {
		opts.TickWaitMax = 60 * time.Second
	}
	opts.Version = cmp.Or(opts.Version, "2.0.0-dev")
	return &Server{opts: opts}
}

func (s *Server) Serve(ctx context.Context) error {
	for br, ctx := bufio.NewReader(s.opts.Stdin), cmp.Or(ctx, context.Background()); ctx.Err() == nil; {
		body, framing, err := readFrame(br)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		var req rpcReq
		var resp *rpcResp
		if err != nil {
			if framing == "" {
				return err
			}
			resp = &rpcResp{"2.0", json.RawMessage("null"), nil, &rpcErr{-32700, err.Error()}}
		} else if json.Unmarshal(body, &req) != nil {
			resp = &rpcResp{"2.0", json.RawMessage("null"), nil, &rpcErr{-32700, "parse error"}}
		} else if len(bytes.TrimSpace(req.ID)) > 0 {
			res, rErr := s.dispatch(ctx, req)
			resp = &rpcResp{"2.0", req.ID, res, rErr}
		}
		if resp != nil {
			raw, mErr := json.Marshal(resp)
			s.writeMu.Lock()
			if mErr == nil && framing == "lsp" {
				_, err = fmt.Fprintf(s.opts.Stdout, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
			} else if mErr == nil {
				_, err = s.opts.Stdout.Write(append(raw, '\n'))
			}
			s.writeMu.Unlock()
			if cmp.Or(mErr, err) != nil {
				return cmp.Or(mErr, err)
			}
		}
	}
	return nil
}

const maxFrameBytes = 10 << 20

func readFrame(br *bufio.Reader) ([]byte, string, error) {
	for {
		line, err := br.ReadString('\n')
		if err != nil && len(line) == 0 {
			return nil, "", err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(trimmed) == "" {
			if err != nil {
				return nil, "", err
			}
			continue
		}
		k, _, ok := strings.Cut(trimmed, ":")
		key := strings.TrimSpace(k)
		if !ok || (!strings.EqualFold(key, "Content-Length") && !strings.EqualFold(key, "Content-Type")) {
			return []byte(trimmed), "ndjson", nil
		}
		n, hdrErr := -1, error(nil)
		for h := trimmed; h != ""; {
			if hk, hv, hOK := strings.Cut(h, ":"); hOK && strings.EqualFold(strings.TrimSpace(hk), "Content-Length") {
				p, cErr := strconv.Atoi(strings.TrimSpace(hv))
				if cErr != nil || p <= 0 {
					hdrErr = cmp.Or(hdrErr, errors.New("invalid Content-Length"))
				} else if p > maxFrameBytes {
					hdrErr = cmp.Or(hdrErr, fmt.Errorf("Content-Length %d exceeds %d byte limit", p, maxFrameBytes))
				} else {
					n = p
				}
			}
			hdr, rErr := br.ReadString('\n')
			if rErr != nil {
				return nil, "", rErr
			}
			h = strings.TrimRight(hdr, "\r\n")
		}
		if hdrErr != nil {
			return nil, "lsp", hdrErr
		}
		if n <= 0 {
			return nil, "lsp", errors.New("missing Content-Length")
		}
		buf := make([]byte, n)
		_, rErr := io.ReadFull(br, buf)
		return buf, "lsp", rErr
	}
}

func (s *Server) dispatch(ctx context.Context, req rpcReq) (any, *rpcErr) {
	if req.JSONRPC != "2.0" || req.Method == "" {
		return nil, &rpcErr{-32600, "invalid request"}
	}
	switch req.Method {
	case "initialize":
		return map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "pr-auto-review", "version": s.opts.Version}}, nil
	case "ping":
		return json.RawMessage("{}"), nil
	case "tools/list":
		out, types := make([]map[string]any, 0, len(catalog)), map[byte]map[string]any{'s': {"type": "string"}, 'b': {"type": "boolean"}, 'i': {"type": "integer", "minimum": 1, "maximum": 200}}
		for _, t := range catalog {
			props := map[string]any{}
			for k, kind := range t.fields {
				props[k] = types[kind]
			}
			schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
			if t.req {
				schema["required"] = []string{"repo"}
			}
			out = append(out, map[string]any{"name": t.name, "description": t.desc, "inputSchema": schema, "annotations": map[string]any{"readOnlyHint": t.ro}})
		}
		return map[string]any{"tools": out}, nil
	case "tools/call":
		return s.handleToolCall(ctx, req.Params)
	default:
		return nil, &rpcErr{-32601, fmt.Sprintf("method %q not found", req.Method)}
	}
}

func (s *Server) handleToolCall(ctx context.Context, raw json.RawMessage) (any, *rpcErr) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || p.Name == "" {
		return nil, &rpcErr{-32602, "invalid tools/call params"}
	}
	idx := slices.IndexFunc(catalog, func(t toolSpec) bool { return t.name == p.Name })
	if idx < 0 {
		return nil, &rpcErr{-32602, fmt.Sprintf("unknown or disallowed tool %q", p.Name)}
	}
	args, err := validateArgs(p.Arguments, catalog[idx].req, catalog[idx].fields)
	if err != nil {
		return nil, &rpcErr{-32602, err.Error()}
	}
	cfgPath, cfg, mode, st, cErr := s.resolveConfig()
	sc, rtDir := harness.ScrubberOf(st), cfg.Secrets.RuntimeDir
	if cErr != nil {
		return errRes(sc, cErr), nil
	}
	switch p.Name {
	case "auto_review_status":
		var snap model.StatusSnapshot
		if daemon.IsRunning(rtDir) {
			err = callDaemon(ctx, rtDir, 30*time.Second, "status.get", nil, &snap)
		} else {
			snap, err = scheduler.ReadStatus(rtDir)
		}
		return snapResult(sc, snap, err), nil
	case "auto_review_list":
		views := make([]map[string]any, 0, len(cfg.Repos))
		for _, r := range cfg.Repos {
			views = append(views, map[string]any{"repo": r.Repo, "paused": r.Paused, "paused_reason": r.PausedReason, "model": r.Model})
		}
		return resOut(sc, false, fmt.Sprintf("%d repository(ies)", len(views)), map[string]any{"ok": true, "config": cfgPath, "repos": views}), nil
	case "auto_review_health":
		return toolHealth(ctx, cfg, mode, st, sc), nil
	case "auto_review_logs":
		n, _ := args["lines"].(int)
		return toolLogs(ctx, rtDir, sc, cmp.Or(n, 50)), nil
	case "auto_review_repo_add":
		return toolRepoAdd(ctx, cfgPath, rtDir, sc, args), nil
	case "auto_review_repo_pause", "auto_review_repo_resume":
		repo, verb, updated := strArg(args, "repo"), "resumed ", model.Config{}
		if p.Name == "auto_review_repo_pause" {
			verb = "paused "
			updated, err = config.RepoPause(cfgPath, repo, strArg(args, "reason"))
		} else {
			updated, err = config.RepoResume(cfgPath, repo)
		}
		return repoResult(sc, verb+repo, cfgPath, updated, repo, err), nil
	default:
		wait, _ := args["wait"].(bool)
		return s.toolTick(ctx, cfg, st, sc, wait), nil
	}
}

func validateArgs(raw json.RawMessage, reqRepo bool, fields map[string]byte) (map[string]any, error) {
	trimmed, rawMap := bytes.TrimSpace(raw), map[string]json.RawMessage{}
	if len(trimmed) > 0 && string(trimmed) != "null" && (json.Unmarshal(trimmed, &rawMap) != nil || rawMap == nil) {
		return nil, errors.New("arguments must be a JSON object")
	}
	out := make(map[string]any, len(rawMap))
	for k, v := range rawMap {
		kind, ok := fields[k]
		if !ok || string(bytes.TrimSpace(v)) == "null" {
			return nil, fmt.Errorf("invalid argument %q", k)
		}
		var err error
		if kind == 's' {
			var s string
			if err = json.Unmarshal(v, &s); err == nil && k == "repo" {
				_, _, err = gitops.ValidateRepoSlug(s)
			}
			out[k] = s
		} else if kind == 'b' {
			var b bool
			err, out[k] = json.Unmarshal(v, &b), b
		} else {
			var n int
			if err = json.Unmarshal(v, &n); err == nil && (n < 1 || n > 200) {
				err = errors.New("lines must be 1..200")
			}
			out[k] = n
		}
		if err != nil {
			return nil, fmt.Errorf("argument %q: %w", k, err)
		}
	}
	if reqRepo && out["repo"] == nil {
		return nil, errors.New("missing required argument \"repo\"")
	}
	return out, nil
}

func (s *Server) resolveConfig() (string, model.Config, string, secret.Store, error) {
	cfgPath, explicit, err := s.opts.ConfigPath, s.opts.ConfigExplicit, error(nil)
	if cfgPath == "" {
		if cfgPath, explicit, err = config.ResolvePath(""); err != nil {
			return "", model.Config{}, "", nil, err
		}
	}
	cfg, err := config.LoadOrDefault(cfgPath, explicit)
	cfg.Secrets.RuntimeDir = cmp.Or(s.opts.RuntimeDir, cfg.Secrets.RuntimeDir)
	mode := cmp.Or(map[bool]string{true: "vps"}[s.opts.VPSMode], cfg.Secrets.Mode)
	var st secret.Store
	if err == nil && mode == "vps" {
		st = secret.NewVPSStore(cfg.Secrets.VPS, io.Discard)
	} else if err == nil && secret.IsTmpfs(cfg.Secrets.RuntimeDir) {
		st, _ = secret.NewTmpfsStore(cfg.Secrets.RuntimeDir)
	}
	return cfgPath, cfg, mode, cmp.Or(st, secret.Store(secret.NewMemoryStore())), err
}

func toolHealth(ctx context.Context, cfg model.Config, mode string, st secret.Store, sc *secret.Scrubber) toolResult {
	if mode != "vps" && daemon.IsRunning(cfg.Secrets.RuntimeDir) {
		var res map[string]any
		if err := callDaemon(ctx, cfg.Secrets.RuntimeDir, 30*time.Second, "health.get", nil, &res); err != nil {
			return errRes(sc, err)
		}
		return resOut(sc, false, "health ok", res)
	}
	var secNames []string
	forges, harnesses := []map[string]any{}, []map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Auth)) {
		p := cfg.Auth[name]
		for _, sn := range []string{p.PrivateKeySecret, p.TokenSecret} {
			if sn != "" && !slices.Contains(secNames, sn) {
				secNames = append(secNames, sn)
			}
		}
		pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if p.Kind == "github-pat" || p.Kind == "github-app" {
			id := model.Identity{}
			fg, fErr := github.New(p, st, nil)
			if fErr == nil {
				if fErr = fg.Health(pCtx, ""); fErr == nil {
					id, fErr = fg.WhoAmI(pCtx)
				}
			}
			forges = append(forges, map[string]any{"profile": name, "kind": p.Kind, "ok": fErr == nil, "login": id.Login, "error": errMsg(sc, fErr)})
		} else if p.Kind == "claude-code" || p.Kind == "agy" {
			h, hErr := factory.New(p, st, "")
			if hErr == nil {
				hErr = h.Probe(pCtx)
			}
			harnesses = append(harnesses, map[string]any{"profile": name, "kind": p.Kind, "ok": hErr == nil, "error": errMsg(sc, hErr)})
		}
		cancel()
	}
	slices.Sort(secNames)
	statuses, err := st.Status(ctx, secNames)
	if err != nil {
		return errRes(sc, err)
	}
	return resOut(sc, false, fmt.Sprintf("mode=%s secrets=%d forges=%d", mode, len(statuses), len(forges)), map[string]any{"ok": true, "mode": mode, "runtime_dir": cfg.Secrets.RuntimeDir, "secrets": statuses, "forges": forges, "harnesses": harnesses})
}

func toolLogs(ctx context.Context, rtDir string, sc *secret.Scrubber, lines int) toolResult {
	if daemon.IsRunning(rtDir) {
		var res map[string]any
		if err := callDaemon(ctx, rtDir, 15*time.Second, "logs.tail", map[string]any{"lines": lines}, &res); err != nil {
			return errRes(sc, err)
		}
		return resOut(sc, false, fmt.Sprintf("tailed up to %d log line(s)", lines), res)
	}
	out := []string{}
	_, err := os.Lstat(filepath.Join(rtDir, "daemon.log"))
	if errors.Is(err, os.ErrNotExist) {
		return resOut(sc, false, "tailed 0 log line(s)", map[string]any{"lines": out})
	}
	if err == nil {
		var lg *daemon.RotatingLog
		if lg, err = daemon.NewRotatingLog(rtDir, daemon.DefaultMaxLogBytes); err == nil {
			defer func() { _ = lg.Close() }()
			if tailed, tErr := lg.Tail(lines); tErr != nil {
				err = tErr
			} else if tailed != nil {
				out = tailed
			}
		}
	}
	if err != nil {
		return errRes(sc, err)
	}
	return resOut(sc, false, fmt.Sprintf("tailed %d log line(s)", len(out)), map[string]any{"lines": out})
}

func toolRepoAdd(ctx context.Context, cfgPath, rtDir string, sc *secret.Scrubber, args map[string]any) toolResult {
	bp := func(k string) *bool { v, ok := args[k].(bool); return map[bool]*bool{true: &v}[ok] }
	rc := model.RepoConfig{
		Repo: strArg(args, "repo"), Model: strArg(args, "model"), Forge: strArg(args, "forge"), ForgeAuth: strArg(args, "forge_auth"),
		Tracker: strArg(args, "tracker"), TrackerAuth: strArg(args, "tracker_auth"), Harness: strArg(args, "harness"), HarnessAuth: strArg(args, "harness_auth"),
		ReviewAll: bp("all"), SelfReview: bp("self_review"), SkipBots: bp("skip_bots"),
	}
	if noVer, _ := args["no_verify"].(bool); !noVer && daemon.IsRunning(rtDir) {
		if err := callDaemon(ctx, rtDir, 30*time.Second, "repo.verify", map[string]any{"repo": rc.Repo, "forge": rc.Forge, "forge_auth": rc.ForgeAuth}, nil); err != nil {
			return errRes(sc, err)
		}
	} else if !noVer {
		owner, name, _ := gitops.ValidateRepoSlug(rc.Repo)
		if root, rErr := gitops.EnsureCloneRoot(""); rErr == nil && owner != "" {
			if dir := filepath.Join(root, owner, name); func() error { _, e := os.Lstat(dir); return e }() == nil {
				if err := cmp.Or(gitops.ScrubCredentials(dir), gitops.WorktreePrune(ctx, dir)); err != nil {
					return errRes(sc, err)
				}
			}
		}
	}
	upd, _ := args["update"].(bool)
	updated, err := config.RepoAdd(cfgPath, rc, upd)
	return repoResult(sc, "added "+rc.Repo, cfgPath, updated, rc.Repo, err)
}

func (s *Server) toolTick(ctx context.Context, cfg model.Config, st secret.Store, sc *secret.Scrubber, wait bool) toolResult {
	rtDir := cfg.Secrets.RuntimeDir
	if daemon.IsRunning(rtDir) {
		if !wait {
			var res map[string]any
			if err := callDaemon(ctx, rtDir, min(s.opts.TickWaitMax, 15*time.Second), "tick.run", map[string]any{"wait": false}, &res); err != nil {
				return errRes(sc, err)
			}
			return resOut(sc, false, "tick triggered", map[string]any{"ok": true, "triggered": true, "wait": false})
		}
		var snap model.StatusSnapshot
		return snapResult(sc, snap, callDaemon(ctx, rtDir, s.opts.TickWaitMax, "tick.run", nil, &snap))
	}
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err == nil {
		defer func() { _ = lock.Close() }()
		tCtx, cancel := context.WithTimeout(ctx, s.opts.TickWaitMax)
		defer cancel()
		var snap model.StatusSnapshot
		snap, err = scheduler.New(scheduler.Options{Store: st}).Tick(tCtx, cfg)
		return snapResult(sc, snap, err)
	}
	return errRes(sc, err)
}

func snapResult(sc *secret.Scrubber, snap model.StatusSnapshot, err error) toolResult {
	var m map[string]any
	if err == nil {
		b, mErr := json.Marshal(snap)
		err = cmp.Or(mErr, json.Unmarshal(b, &m))
	}
	if err != nil {
		return errRes(sc, err)
	}
	m["ok"] = true
	return resOut(sc, false, fmt.Sprintf("phase=%s active=%d queued=%d", snap.Phase, len(snap.Active), len(snap.Queued)), m)
}

func repoResult(sc *secret.Scrubber, text, cfgPath string, cfg model.Config, slug string, err error) toolResult {
	if err != nil {
		return errRes(sc, err)
	}
	var found model.RepoConfig
	for _, r := range cfg.Repos {
		if strings.EqualFold(r.Repo, slug) {
			found = r
			break
		}
	}
	return resOut(sc, false, text, map[string]any{"ok": true, "config": cfgPath, "repo": map[string]any{"repo": found.Repo, "paused": found.Paused, "paused_reason": found.PausedReason, "model": found.Model}})
}

func callDaemon(ctx context.Context, rtDir string, timeout time.Duration, method string, params, out any) error {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := daemon.Dial(tCtx, rtDir)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return c.Call(tCtx, method, params, out)
}

func resOut(sc *secret.Scrubber, isErr bool, text string, data map[string]any) toolResult {
	return toolResult{[]map[string]string{{"type": "text", "text": sc.Scrub(text)}}, scrubAny(sc, data).(map[string]any), isErr}
}
func errRes(sc *secret.Scrubber, err error) toolResult {
	msg := sc.Scrub(err.Error())
	return resOut(sc, true, msg, map[string]any{"ok": false, "error": msg})
}
func errMsg(sc *secret.Scrubber, err error) string {
	if err == nil {
		return ""
	}
	return sc.Scrub(err.Error())
}
func strArg(args map[string]any, k string) string { s, _ := args[k].(string); return s }
func scrubAny(sc *secret.Scrubber, v any) any {
	switch x := v.(type) {
	case string:
		return sc.Scrub(x)
	case []string:
		for i, s := range x {
			x[i] = sc.Scrub(s)
		}
	case []any:
		for i, e := range x {
			x[i] = scrubAny(sc, e)
		}
	case map[string]any:
		for k, val := range x {
			x[k] = scrubAny(sc, val)
		}
	}
	return v
}
