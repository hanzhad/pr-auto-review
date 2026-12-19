package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/mcp"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func frameLSP(payload any) []byte {
	body, ok := payload.([]byte)
	if !ok {
		body, _ = json.Marshal(payload)
	}
	return []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body))
}

func frameNDJSON(payload any) []byte {
	body, ok := payload.([]byte)
	if !ok {
		body, _ = json.Marshal(payload)
	}
	return append(bytes.TrimRight(body, "\r\n"), '\n')
}

func readLSPFrame(r *bufio.Reader) (json.RawMessage, error) {
	contentLen := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if k, v, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid Content-Length %q", v)
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, errors.New("missing Content-Length header")
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return json.RawMessage(buf), nil
}

func readNDJSONFrame(r *bufio.Reader) (json.RawMessage, error) {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && len(bytes.TrimSpace(line)) > 0 {
				return json.RawMessage(bytes.TrimSpace(line)), nil
			}
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			return json.RawMessage(trimmed), nil
		}
	}
}

func runMCPSession(t *testing.T, opts mcp.Options, framing string, messages ...any) ([]json.RawMessage, string) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errBuf bytes.Buffer

	opts.Stdin = inR
	opts.Stdout = outW
	opts.Stderr = &errBuf

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		defer func() { _ = outW.Close() }()
		serveDone <- mcp.New(opts).Serve(ctx)
	}()

	writeErr := make(chan error, 1)
	go func() {
		defer func() { _ = inW.Close() }()
		for _, m := range messages {
			var frame []byte
			if framing == "lsp" {
				frame = frameLSP(m)
			} else {
				frame = frameNDJSON(m)
			}
			if _, err := inW.Write(frame); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}()

	br := bufio.NewReader(outR)
	var out []json.RawMessage
	for {
		var raw json.RawMessage
		var err error
		if framing == "lsp" {
			raw, err = readLSPFrame(br)
		} else {
			raw, err = readNDJSONFrame(br)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read %s response: %v (stderr=%q)", framing, err, errBuf.String())
		}
		out = append(out, raw)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write %s requests: %v", framing, err)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve(%s) returned error: %v (stderr=%q)", framing, err, errBuf.String())
	}
	return out, errBuf.String()
}

func decodeRPC(t *testing.T, raw json.RawMessage) rpcResp {
	t.Helper()
	var r rpcResp
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("unmarshal rpc response %q: %v", string(raw), err)
	}
	if r.JSONRPC != "2.0" {
		t.Fatalf("expected jsonrpc 2.0, got %q", r.JSONRPC)
	}
	return r
}

func assertToolResult(t *testing.T, raw json.RawMessage, wantErr bool) (string, map[string]any) {
	t.Helper()
	r := decodeRPC(t, raw)
	if r.Error != nil {
		t.Fatalf("expected tool result, got JSON-RPC error %+v", r.Error)
	}
	var obj map[string]any
	if err := json.Unmarshal(r.Result, &obj); err != nil {
		t.Fatalf("unmarshal tool result %q: %v", string(r.Result), err)
	}
	isErrVal, hasIsErr := obj["isError"]
	if !hasIsErr {
		t.Fatalf("tool result missing explicit isError field: %s", string(r.Result))
	}
	isErrBool, ok := isErrVal.(bool)
	if !ok || isErrBool != wantErr {
		t.Fatalf("isError = %v (ok=%v), want %v (result=%s)", isErrVal, ok, wantErr, string(r.Result))
	}
	content, ok := obj["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("tool result missing content[0]: %s", string(r.Result))
	}
	item, ok := content[0].(map[string]any)
	if !ok || item["type"] != "text" {
		t.Fatalf("content[0] invalid: %v", content[0])
	}
	text, _ := item["text"].(string)
	if strings.TrimSpace(text) == "" {
		t.Fatalf("content[0].text must be non-empty: %s", string(r.Result))
	}
	structured, ok := obj["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("tool result missing structuredContent object: %s", string(r.Result))
	}
	return text, structured
}

func shortMCPTmpDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestFramingLifecycleAndToolCatalog(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("version: 2\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	expectedTools := map[string]bool{
		"auto_review_status":      true,
		"auto_review_list":        true,
		"auto_review_health":      true,
		"auto_review_logs":        true,
		"auto_review_repo_add":    false,
		"auto_review_repo_pause":  false,
		"auto_review_repo_resume": false,
		"auto_review_tick":        false,
	}

	for _, framing := range []string{"ndjson", "lsp"} {
		t.Run(framing, func(t *testing.T) {
			resps, _ := runMCPSession(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true}, framing,
				map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test"}}},
				map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
				map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"},
				map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
				map[string]any{"jsonrpc": "2.0", "id": 4, "method": "resources/list"},
				[]byte("{bad-json"),
				map[string]any{"jsonrpc": "2.0", "id": 5, "method": "ping"},
			)
			if len(resps) != 6 {
				t.Fatalf("expected 6 responses (silent notification), got %d", len(resps))
			}

			rInit := decodeRPC(t, resps[0])
			if rInit.Error != nil || string(rInit.ID) != "1" {
				t.Fatalf("initialize failed: %+v", rInit)
			}
			var initRes struct {
				ProtocolVersion string         `json:"protocolVersion"`
				Capabilities    map[string]any `json:"capabilities"`
				ServerInfo      struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"serverInfo"`
			}
			if err := json.Unmarshal(rInit.Result, &initRes); err != nil || initRes.ProtocolVersion == "" || initRes.ServerInfo.Name == "" || initRes.Capabilities["tools"] == nil {
				t.Fatalf("invalid initialize result %s: %v", string(rInit.Result), err)
			}

			rPing := decodeRPC(t, resps[1])
			if rPing.Error != nil || string(rPing.ID) != "2" || string(bytes.TrimSpace(rPing.Result)) != "{}" {
				t.Fatalf("ping failed: id=%s err=%+v result=%s", string(rPing.ID), rPing.Error, string(rPing.Result))
			}

			rList := decodeRPC(t, resps[2])
			if rList.Error != nil || string(rList.ID) != "3" {
				t.Fatalf("tools/list failed: %+v", rList)
			}
			var listRes struct {
				Tools []struct {
					Name        string         `json:"name"`
					Description string         `json:"description"`
					InputSchema map[string]any `json:"inputSchema"`
					Annotations *struct {
						ReadOnlyHint *bool `json:"readOnlyHint"`
					} `json:"annotations"`
				} `json:"tools"`
			}
			if err := json.Unmarshal(rList.Result, &listRes); err != nil {
				t.Fatalf("unmarshal tools/list: %v", err)
			}
			if len(listRes.Tools) != len(expectedTools) {
				t.Fatalf("expected %d tools, got %d (%s)", len(expectedTools), len(listRes.Tools), string(rList.Result))
			}
			seen := map[string]bool{}
			for _, tool := range listRes.Tools {
				wantRO, ok := expectedTools[tool.Name]
				if !ok || seen[tool.Name] {
					t.Fatalf("unexpected or duplicate tool %q", tool.Name)
				}
				seen[tool.Name] = true
				if strings.TrimSpace(tool.Description) == "" {
					t.Fatalf("tool %q missing description", tool.Name)
				}
				if tool.InputSchema["type"] != "object" {
					t.Fatalf("tool %q inputSchema.type = %v, want object", tool.Name, tool.InputSchema["type"])
				}
				if addProps, has := tool.InputSchema["additionalProperties"]; !has || addProps != false {
					t.Fatalf("tool %q must set additionalProperties: false, got %v", tool.Name, tool.InputSchema)
				}
				if tool.Annotations == nil || tool.Annotations.ReadOnlyHint == nil || *tool.Annotations.ReadOnlyHint != wantRO {
					t.Fatalf("tool %q readOnlyHint = %+v, want %v", tool.Name, tool.Annotations, wantRO)
				}
			}

			rUnknown := decodeRPC(t, resps[3])
			if rUnknown.Error == nil || rUnknown.Error.Code != -32601 {
				t.Fatalf("unknown method expected -32601, got %+v", rUnknown.Error)
			}
			rParse := decodeRPC(t, resps[4])
			if rParse.Error == nil || rParse.Error.Code != -32700 {
				t.Fatalf("malformed JSON expected -32700, got %+v", rParse.Error)
			}
			rPing2 := decodeRPC(t, resps[5])
			if rPing2.Error != nil || string(rPing2.ID) != "5" {
				t.Fatalf("loop crashed after errors: %+v", rPing2)
			}
		})
	}
}

func TestToolsLiveDaemonAndConfigWorkflow(t *testing.T) {
	base := shortMCPTmpDir(t, "ar-mcp-*")
	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")

	patTok := "gh" + "p_" + strings.Repeat("McpLive9X", 4)
	skTok := "sk-" + "ant-" + strings.Repeat("McpAnth8Y", 3)

	var healthStatus atomic.Int64
	healthStatus.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+patTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized " + r.Header.Get("Authorization")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			st := int(healthStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"login":"alice","type":"User"}`))
				return
			}
			_, _ = w.Write([]byte("denied Bearer " + patTok + " and " + skTok))
		case "/repos/acme/api", "/repos/acme/webapp":
			_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
		case "/repos/acme/api/pulls":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgYAML := fmt.Sprintf(`version: 2
interval: "1h"
concurrency: 1
slots_per_tick: 1
secrets:
  mode: ram
  runtime_dir: %q
auth:
  pat:
    kind: github-pat
    token_secret: gh-pat
    base_url: %q
  agy-auth:
    kind: agy
defaults:
  forge: github
  forge_auth: pat
  tracker: github-issues
  harness: claude-code
  model: sonnet
repos:
  - repo: acme/api
`, rtDir, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	st := secret.NewMemoryStore()
	if err := st.Import(context.Background(), map[string][]byte{"gh-pat": []byte(patTok), "sk-key": []byte(skTok)}); err != nil {
		t.Fatalf("Import secrets: %v", err)
	}

	evCh := make(chan daemon.Event, 16)
	d, err := daemon.New(daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: st,
		AvailMemoryMB: func() (int, bool) { return 8192, true },
		ReviewFunc:    func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
		OnEvent: func(ev daemon.Event) {
			select {
			case evCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	dCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(dCtx) }()
	t.Cleanup(func() { cancel(); <-runDone })

	readyTimer := time.NewTimer(5 * time.Second)
	defer readyTimer.Stop()
	for ready := false; !ready; {
		select {
		case ev := <-evCh:
			if ev.Event == "daemon.ready" {
				ready = true
			}
		case err := <-runDone:
			t.Fatalf("daemon exited prematurely: %v", err)
		case <-readyTimer.C:
			t.Fatal("timed out waiting for daemon.ready")
		}
	}
	if !daemon.IsRunning(rtDir) {
		t.Fatal("daemon failed to start")
	}

	call := func(id int, name string, args map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
	}

	resps, errOut := runMCPSession(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir}, "ndjson",
		call(1, "auto_review_status", map[string]any{}),
		call(2, "auto_review_health", map[string]any{}),
		call(3, "auto_review_logs", map[string]any{"lines": 10}),
		call(4, "auto_review_repo_add", map[string]any{"repo": "acme/webapp", "harness": "agy", "harness_auth": "agy-auth", "model": "pro", "all": true, "no_verify": true}),
		call(5, "auto_review_repo_add", map[string]any{"repo": "acme/webapp", "no_verify": true}),
		call(6, "auto_review_repo_pause", map[string]any{"repo": "acme/webapp", "reason": "freeze"}),
		call(7, "auto_review_list", map[string]any{}),
		call(8, "auto_review_repo_resume", map[string]any{"repo": "acme/webapp"}),
		call(9, "auto_review_tick", map[string]any{"repo": "acme/api"}),
		call(10, "auto_review_tick", map[string]any{"repo": "acme/api", "wait": true}),
	)
	if len(resps) != 10 {
		t.Fatalf("expected 10 responses, got %d", len(resps))
	}

	_, stData := assertToolResult(t, resps[0], false)
	if stData["phase"] == "" {
		t.Fatalf("status missing phase: %v", stData)
	}
	_, hData := assertToolResult(t, resps[1], false)
	if rawH, _ := json.Marshal(hData); !strings.Contains(string(rawH), `"alice"`) {
		t.Fatalf("health missing live daemon login alice: %s", rawH)
	}
	_, logData := assertToolResult(t, resps[2], false)
	if lines, ok := logData["lines"].([]any); !ok || len(lines) == 0 {
		t.Fatalf("logs expected non-empty lines, got %v", logData)
	}
	assertToolResult(t, resps[3], false)
	assertToolResult(t, resps[4], true) // duplicate add without update fails cleanly with isError=true
	assertToolResult(t, resps[5], false)
	_, listData := assertToolResult(t, resps[6], false)
	if rawL, _ := json.Marshal(listData); !strings.Contains(string(rawL), "acme/webapp") || !strings.Contains(string(rawL), "freeze") {
		t.Fatalf("list missing paused webapp: %s", rawL)
	}
	assertToolResult(t, resps[7], false)
	assertToolResult(t, resps[8], false)
	_, tickWaitData := assertToolResult(t, resps[9], false)
	if tickWaitData["phase"] == "" {
		t.Fatalf("tick wait=true missing status snapshot phase: %v", tickWaitData)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil || len(cfg.Repos) != 2 || cfg.Repos[1].Repo != "acme/webapp" || cfg.Repos[1].Harness != "agy" || cfg.Repos[1].Model != "pro" || cfg.Repos[1].Paused {
		t.Fatalf("unexpected persisted config after MCP mutations: err=%v repos=%+v", err, cfg.Repos)
	}

	// Verify health error scrubbing when upstream fails and echoes secret tokens.
	healthStatus.Store(http.StatusUnauthorized)
	errResps, errOut2 := runMCPSession(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir}, "ndjson",
		call(11, "auto_review_health", map[string]any{}),
	)
	assertToolResult(t, errResps[0], false)

	var rawAll strings.Builder
	rawAll.WriteString(errOut)
	rawAll.WriteString(errOut2)
	for _, r := range append(resps, errResps...) {
		rawAll.Write(r)
	}
	for _, sec := range []string{patTok, skTok} {
		if strings.Contains(rawAll.String(), sec) {
			t.Fatalf("MCP output leaked secret material")
		}
	}
}

func TestSecurityBoundariesSchemaValidationAndTickTimeout(t *testing.T) {
	base := shortMCPTmpDir(t, "ar-mcps-*")
	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", rtDir)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	call := func(id int, name string, args map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
	}

	// 1. Secret and unknown tools rejected with -32602; schema violations rejected with -32602.
	var msgs []any
	id := 1
	for _, badTool := range []string{"secret.get", "auto_review_secret_get", "token", "claude-token", "credential", "unlock-token", "login", "unknown_tool", ""} {
		msgs = append(msgs, call(id, badTool, map[string]any{}))
		id++
	}
	badParams := []struct {
		name string
		args map[string]any
	}{
		{"auto_review_status", map[string]any{"extra": 1}},
		{"auto_review_list", map[string]any{"extra": true}},
		{"auto_review_health", map[string]any{"extra": "x"}},
		{"auto_review_logs", map[string]any{"lines": 0}},
		{"auto_review_logs", map[string]any{"lines": -5}},
		{"auto_review_logs", map[string]any{"lines": 201}},
		{"auto_review_logs", map[string]any{"lines": 10, "extra": 1}},
		{"auto_review_repo_add", map[string]any{}},
		{"auto_review_repo_add", map[string]any{"repo": "bad-slug"}},
		{"auto_review_repo_add", map[string]any{"repo": "acme/api", "extra": 1}},
		{"auto_review_repo_pause", map[string]any{}},
		{"auto_review_repo_pause", map[string]any{"repo": "acme/api", "extra": 1}},
		{"auto_review_repo_resume", map[string]any{}},
		{"auto_review_repo_resume", map[string]any{"repo": "acme/api", "extra": 1}},
		{"auto_review_tick", map[string]any{"repo": "acme/api", "extra": 1}},
	}
	for _, tc := range badParams {
		msgs = append(msgs, call(id, tc.name, tc.args))
		id++
	}
	// Runtime tool failures with daemon stopped must return isError=true without crashing loop.
	runtimeFailStart := id
	msgs = append(msgs,
		call(id, "auto_review_repo_pause", map[string]any{"repo": "acme/missing"}),
		call(id+1, "auto_review_logs", map[string]any{"lines": 5}),
		call(id+2, "auto_review_status", map[string]any{}),
		map[string]any{"jsonrpc": "2.0", "id": id + 3, "method": "ping"},
	)

	resps, _ := runMCPSession(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir}, "ndjson", msgs...)
	if len(resps) != len(msgs) {
		t.Fatalf("expected %d responses, got %d", len(msgs), len(resps))
	}
	for i := 0; i < runtimeFailStart-1; i++ {
		r := decodeRPC(t, resps[i])
		if r.Error == nil || r.Error.Code != -32602 {
			t.Fatalf("case %d expected -32602, got err=%+v result=%s", i, r.Error, string(resps[i]))
		}
	}
	assertToolResult(t, resps[runtimeFailStart-1], true)
	_, emptyLogs := assertToolResult(t, resps[runtimeFailStart], false)
	if lines, ok := emptyLogs["lines"].([]any); !ok || len(lines) != 0 {
		t.Fatalf("auto_review_logs without daemon.log expected empty lines:[], got %+v", emptyLogs)
	}
	_, stoppedSt := assertToolResult(t, resps[runtimeFailStart+1], false)
	if stoppedSt["phase"] != "stopped" {
		t.Fatalf("expected phase=stopped when daemon down, got %v", stoppedSt)
	}
	if p := decodeRPC(t, resps[runtimeFailStart+2]); p.Error != nil {
		t.Fatalf("ping after errors failed: %+v", p.Error)
	}

	// 2. Mock slow control.sock to verify non-blocking wait=false and bounded wait=true timeout.
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatalf("MkdirAll rtDir: %v", err)
	}
	sockPath := filepath.Join(rtDir, "control.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen control.sock: %v", err)
	}
	defer func() { _ = ln.Close() }()
	_ = os.Chmod(sockPath, 0o600)

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				dec := json.NewDecoder(conn)
				enc := json.NewEncoder(conn)
				for {
					var req struct {
						ID     int64           `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if dec.Decode(&req) != nil {
						return
					}
					if req.Method == "tick.run" {
						var p struct {
							Wait *bool `json:"wait"`
						}
						if json.Unmarshal(req.Params, &p) == nil && p.Wait != nil && !*p.Wait {
							_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"triggered": true}})
							continue
						}
						<-release
					}
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": model.StatusSnapshot{Phase: "idle", IntervalS: 60}})
				}
			}(c)
		}
	}()

	start := time.Now()
	tResps, _ := runMCPSession(t, mcp.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, TickWaitMax: 80 * time.Millisecond,
	}, "ndjson",
		call(1, "auto_review_tick", map[string]any{"repo": "acme/api", "wait": false}),
		call(2, "auto_review_tick", map[string]any{"repo": "acme/api", "wait": true}),
		map[string]any{"jsonrpc": "2.0", "id": 3, "method": "ping"},
	)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("bounded wait=true tick took too long: %v", elapsed)
	}
	assertToolResult(t, tResps[0], false) // wait=false returns immediately while control.sock blocks
	assertToolResult(t, tResps[1], true)  // wait=true hits bounded TickWaitMax timeout cleanly
	if p := decodeRPC(t, tResps[2]); p.Error != nil {
		t.Fatalf("ping after bounded tick timeout failed: %+v", p.Error)
	}
}

func startTestMCP(t *testing.T, opts mcp.Options) (io.WriteCloser, *bufio.Reader, chan error) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	opts.Stdin, opts.Stdout, opts.Stderr = inR, outW, io.Discard
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { defer func() { _ = outW.Close() }(); done <- mcp.New(opts).Serve(ctx) }()
	return inW, bufio.NewReader(outR), done
}

func TestOversizedContentLengthRejectedCleanly(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("version: 2\n"), 0o600)
	for _, cl := range []string{"9223372036854775807", "2147483647"} {
		t.Run("len_"+cl, func(t *testing.T) {
			inW, br, done := startTestMCP(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true})
			go func() { _, _ = fmt.Fprintf(inW, "Content-Length: %s\r\n\r\n", cl); _ = inW.Close() }()
			raw, err := readLSPFrame(br)
			if err != nil {
				t.Fatalf("readLSPFrame: %v", err)
			}
			if r := decodeRPC(t, raw); r.Error == nil || r.Error.Code != -32700 {
				t.Fatalf("expected -32700 for Content-Length %s, got %+v", cl, r)
			}
			if err := <-done; err != nil {
				t.Fatalf("Serve: %v", err)
			}
		})
	}
}

func TestAutoReviewTickWaitFalseDispatchesSynchronouslyBeforeReturn(t *testing.T) {
	base := shortMCPTmpDir(t, "ar-msync-*")
	rtDir, cfgPath := filepath.Join(base, "rt"), filepath.Join(base, "config.yaml")
	_ = os.MkdirAll(rtDir, 0o700)
	_ = os.WriteFile(cfgPath, []byte(fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\n", rtDir)), 0o600)
	ln, err := net.Listen("unix", filepath.Join(rtDir, "control.sock"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	_ = os.Chmod(filepath.Join(rtDir, "control.sock"), 0o600)

	seenTickRun := make(chan struct{})
	allowReply := make(chan struct{})
	var seenOnce, replyOnce sync.Once
	unblockReply := func() { replyOnce.Do(func() { close(allowReply) }) }
	t.Cleanup(unblockReply)

	var dispatched, gotWaitFalse atomic.Bool
	go func() {
		for conn, err := ln.Accept(); err == nil; conn, err = ln.Accept() {
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				for dec, enc := json.NewDecoder(c), json.NewEncoder(c); ; {
					var req struct {
						ID     int64
						Method string
						Params json.RawMessage
					}
					if dec.Decode(&req) != nil {
						return
					}
					if req.Method == "tick.run" {
						var p struct{ Wait *bool }
						gotWaitFalse.Store(json.Unmarshal(req.Params, &p) == nil && p.Wait != nil && !*p.Wait)
						seenOnce.Do(func() { close(seenTickRun) })
						<-allowReply
						dispatched.Store(true)
					}
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"triggered": true}})
				}
			}(conn)
		}
	}()

	inW, br, done := startTestMCP(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir})
	type readResult struct {
		raw json.RawMessage
		err error
	}
	respCh := make(chan readResult, 1)
	go func() {
		raw, err := readNDJSONFrame(br)
		respCh <- readResult{raw: raw, err: err}
	}()

	_, _ = inW.Write(frameNDJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "auto_review_tick", "arguments": map[string]any{"repo": "acme/api", "wait": false}}}))

	seenTimer := time.NewTimer(5 * time.Second)
	defer seenTimer.Stop()
	select {
	case <-seenTickRun:
	case res := <-respCh:
		t.Fatalf("auto_review_tick returned before tick.run RPC arrived: raw=%s err=%v", string(res.raw), res.err)
	case <-seenTimer.C:
		t.Fatal("timed out waiting for tick.run RPC")
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	buf := make([]byte, 64*1024)
	for {
		select {
		case res := <-respCh:
			t.Fatalf("auto_review_tick returned before tick.run RPC completed: raw=%s err=%v", string(res.raw), res.err)
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for auto_review_tick to block inside daemon.Client.Call")
		default:
		}
		var n int
		for {
			n = runtime.Stack(buf, true)
			if n < len(buf) || len(buf) >= 1<<20 {
				break
			}
			buf = make([]byte, len(buf)*2)
		}
		inSyncCall := false
		for _, block := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(block, "internal/mcp.(*Server).Serve") &&
				strings.Contains(block, "internal/daemon.(*Client).Call") {
				inSyncCall = true
				break
			}
		}
		if inSyncCall {
			break
		}
		runtime.Gosched()
	}

	unblockReply()

	respTimer := time.NewTimer(5 * time.Second)
	defer respTimer.Stop()
	var raw json.RawMessage
	select {
	case res := <-respCh:
		if res.err != nil {
			t.Fatalf("readNDJSONFrame: %v", res.err)
		}
		raw = res.raw
	case <-respTimer.C:
		t.Fatal("timed out waiting for auto_review_tick response")
	}
	if !dispatched.Load() || !gotWaitFalse.Load() {
		t.Fatalf("tick.run(wait:false) not dispatched synchronously before response (dispatched=%v gotWaitFalse=%v)", dispatched.Load(), gotWaitFalse.Load())
	}
	_ = inW.Close()
	assertToolResult(t, raw, false)
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestOfflineAutoReviewHealthReportsTrackersAndFaultedHarnesses(t *testing.T) {
	base := t.TempDir()
	rtDir := filepath.Join(base, "rt")
	if secret.IsTmpfs("/dev/shm") {
		shmDir, err := os.MkdirTemp("/dev/shm", "ar-mcph-*")
		if err != nil {
			t.Fatalf("MkdirTemp /dev/shm: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shmDir) })
		rtDir = filepath.Join(shmDir, "rt")
		ts, err := secret.NewTmpfsStore(rtDir)
		if err != nil {
			t.Fatalf("NewTmpfsStore: %v", err)
		}
		_ = ts.Set(context.Background(), "gh-pat", []byte("gh"+"p_"+strings.Repeat("OffHealth", 4)))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/graphql" {
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"bot"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"login":"bot","type":"User"}`))
	}))
	defer srv.Close()

	cfgPath := filepath.Join(base, "config.yaml")
	cfgYAML := fmt.Sprintf("version: 2\nsecrets:\n  mode: ram\n  runtime_dir: %q\nauth:\n  pat:\n    kind: github-pat\n    token_secret: gh-pat\n    base_url: %q\n  claude:\n    kind: claude-code\ndefaults:\n  forge: github\n  forge_auth: pat\n  tracker: github-issues\n  harness: claude-code\n  harness_auth: claude\n  model: sonnet\nrepos:\n  - repo: acme/api\n", rtDir, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := harness.LatchFault(rtDir, "claude-code", "sonnet", "", "401 expired", nil); err != nil {
		t.Fatalf("LatchFault: %v", err)
	}
	if daemon.IsRunning(rtDir) {
		t.Fatal("expected daemon.IsRunning == false")
	}

	resps, _ := runMCPSession(t, mcp.Options{ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir}, "ndjson",
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "auto_review_health", "arguments": map[string]any{}}},
	)
	if len(resps) != 1 {
		t.Fatalf("expected 1 response, got %d", len(resps))
	}
	_, data := assertToolResult(t, resps[0], false)
	trackers, ok := data["trackers"].([]any)
	if !ok || len(trackers) != 1 || trackers[0].(map[string]any)["kind"] != "github-issues" {
		t.Fatalf("expected trackers with github-issues, got %v", data["trackers"])
	}
	harnesses, ok := data["harnesses"].([]any)
	if !ok || len(harnesses) != 1 {
		t.Fatalf("expected 1 harness entry, got %v", data["harnesses"])
	}
	h0 := harnesses[0].(map[string]any)
	if h0["profile"] != "claude" || h0["faulted"] != true || h0["ok"] != false {
		t.Fatalf("expected faulted=true ok=false for claude harness, got %v", h0)
	}
}
