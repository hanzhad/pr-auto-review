package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestMCPMainHelpAndRejectsJSON(t *testing.T) {
	code, out, errOut := runMainCLI(t, testBinary, nil, "", "--help")
	if code != 0 || !strings.Contains(out+errOut, "mcp") {
		t.Fatalf("root --help missing mcp: code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = runMainCLI(t, testBinary, nil, "", "mcp", "--help")
	if code != 0 || !strings.Contains(strings.ToLower(out+errOut), "mcp") {
		t.Fatalf("mcp --help failed: code=%d out=%q err=%q", code, out, errOut)
	}

	for _, args := range [][]string{
		{"mcp", "--json"},
		{"mcp", "--json=true"},
		{"mcp", "--unknown-flag"},
	} {
		c, o, e := runMainCLI(t, testBinary, nil, "", args...)
		if c == 0 {
			t.Fatalf("expected non-zero exit for %v", args)
		}
		if strings.TrimSpace(o) != "" {
			t.Fatalf("%v corrupted stdout with %q (must leave stdio clean)", args, o)
		}
		if strings.TrimSpace(e) == "" {
			t.Fatalf("%v expected error message on stderr", args)
		}
	}
}

func TestMCPMainSubprocessFramingAndControlSock(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "ar-mcpm-*")
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")
	cfgYAML := fmt.Sprintf("version: 2\ninterval: \"1h\"\nsecrets:\n  mode: ram\n  runtime_dir: %q\nrepos:\n  - repo: acme/api\n", rtDir)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	evCh := make(chan daemon.Event, 16)
	d, err := daemon.New(daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: secret.NewMemoryStore(),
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
		t.Fatal("daemon not running")
	}

	// 1. NDJSON stdio session through compiled binary.
	ndjsonReq := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"cli-test"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"auto_review_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"secret.get","arguments":{}}}`,
	}, "\n") + "\n"

	code, out, errOut := runMainCLI(t, testBinary, nil, ndjsonReq, "mcp", "--config", cfgPath, "--runtime-dir", rtDir)
	if code != 0 {
		t.Fatalf("mcp NDJSON subprocess failed code=%d out=%q err=%q", code, out, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 NDJSON responses (notification silent), got %d: %q", len(lines), out)
	}
	var errResp struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &errResp); err != nil || errResp.Error == nil || errResp.Error.Code != -32602 {
		t.Fatalf("secret.get expected -32602, got %q (err=%v)", lines[3], err)
	}

	// 2. Content-Length LSP-style stdio session through compiled binary.
	frame := func(s string) string { return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(s), s) }
	lspReq := frame(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"lsp-test"}}}`) +
		frame(`{"jsonrpc":"2.0","id":2,"method":"ping"}`) +
		frame(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"auto_review_list","arguments":{}}}`)

	cmd := exec.Command(testBinary, "mcp", "--config", cfgPath, "--runtime-dir", rtDir)
	cmd.Stdin = strings.NewReader(lspReq)
	var lspOut, lspErr bytes.Buffer
	cmd.Stdout = &lspOut
	cmd.Stderr = &lspErr
	if err := cmd.Run(); err != nil {
		t.Fatalf("mcp LSP subprocess failed: %v (stderr=%q)", err, lspErr.String())
	}
	br := bufio.NewReader(&lspOut)
	for wantID := 1; wantID <= 3; wantID++ {
		cl := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read LSP header #%d: %v", wantID, err)
			}
			tLine := strings.TrimRight(line, "\r\n")
			if tLine == "" {
				break
			}
			if k, v, ok := strings.Cut(tLine, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
				cl, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if cl <= 0 {
			t.Fatalf("invalid Content-Length %d on frame #%d", cl, wantID)
		}
		body := make([]byte, cl)
		if _, err := io.ReadFull(br, body); err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("read LSP body #%d: %v", wantID, err)
		}
		var resp map[string]any
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("unmarshal LSP body #%d (%q): %v", wantID, string(body), err)
		}
	}
}
