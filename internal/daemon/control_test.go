package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/prompt"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestCheckPeerUID(t *testing.T) {
	cases := []struct {
		name        string
		peerUID     int
		expectedUID int
		wantErr     bool
	}{
		{name: "matching_uid", peerUID: 10001, expectedUID: 10001, wantErr: false},
		{name: "matching_zero", peerUID: 0, expectedUID: 0, wantErr: false},
		{name: "reviewer_uid_rejected", peerUID: 10002, expectedUID: 10001, wantErr: true},
		{name: "root_uid_rejected_for_non_root", peerUID: 0, expectedUID: 10001, wantErr: true},
		{name: "negative_uid_rejected", peerUID: -1, expectedUID: 10001, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := daemon.CheckPeerUID(tc.peerUID, tc.expectedUID)
			if tc.wantErr && err == nil {
				t.Fatalf("CheckPeerUID(%d, %d) = nil, want error", tc.peerUID, tc.expectedUID)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("CheckPeerUID(%d, %d) unexpected error: %v", tc.peerUID, tc.expectedUID, err)
			}
		})
	}
}

func TestControlSockPermissionsAllowlistAndClient(t *testing.T) {
	prepFakeBwrapIfNeeded(t)

	base := shortTmpDir(t, "ar-ctl-*")
	_ = os.Chmod(base, 0o755)
	rtDir := filepath.Join(base, "rt")
	matRoot := filepath.Join(base, "material")
	cloneRoot := filepath.Join(base, "clones")
	t.Setenv("AUTO_REVIEW_MATERIAL_ROOT", matRoot)
	t.Setenv("AUTO_REVIEW_CLONE_ROOT", cloneRoot)

	cfgPath := filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

	st := secret.NewMemoryStore()
	secretVal := "gh" + "p_" + strings.Repeat("A1b2C3", 7)
	if err := st.Set(context.Background(), "pat-tok", []byte(secretVal)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}

	fg := newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	mark, err := prompt.FormatReviewWithMark("ok", "sha1", model.Verdict{Kind: model.VerdictClean}, 1700000000)
	if err != nil {
		t.Fatalf("FormatReviewWithMark: %v", err)
	}
	fg.prs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}
	fg.reviewsByPR[1] = []model.Review{{ID: 11, Author: "bot[bot]", CommitID: "sha1", State: "APPROVED", Body: mark}}

	evCh := make(chan daemon.Event, 32)
	opts := daemon.Options{
		ConfigPath:     cfgPath,
		ConfigExplicit: true,
		RuntimeDir:     rtDir,
		MaterialRoot:   matRoot,
		CloneRoot:      cloneRoot,
		Store:          st,
		AvailMemoryMB:  func() (int, bool) { return 8192, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
		OnEvent: func(ev daemon.Event) {
			select {
			case evCh <- ev:
			default:
			}
		},
	}
	d, err := daemon.New(opts)
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- d.Run(ctx) }()

	waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

	sockPath := filepath.Join(rtDir, "control.sock")
	info, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("Lstat control.sock: %v", err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("control.sock mode = %v, want socket 0600", info.Mode())
	}
	if !daemon.IsRunning(rtDir) {
		t.Fatal("daemon.IsRunning = false while daemon is active")
	}

	// Second daemon startup fails cleanly without disrupting active control.sock.
	opts2 := opts
	opts2.OnEvent = nil
	if d2, err2 := daemon.New(opts2); err2 == nil {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		err2 = d2.Run(ctx2)
		cancel2()
		if err2 == nil {
			t.Fatal("expected second daemon to fail while daemon.lock is held")
		}
	}

	client, err := daemon.Dial(ctx, rtDir)
	if err != nil {
		t.Fatalf("daemon.Dial: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Exercise all 10 allowlisted JSON-RPC methods.
	var snap model.StatusSnapshot
	if err := client.Call(ctx, "tick.run", nil, &snap); err != nil {
		t.Fatalf("tick.run: %v", err)
	}
	if err := client.Call(ctx, "status.get", nil, &snap); err != nil || snap.Phase == "" {
		t.Fatalf("status.get: snap=%+v err=%v", snap, err)
	}

	var health map[string]any
	if err := client.Call(ctx, "health.get", nil, &health); err != nil || health["ok"] != true {
		t.Fatalf("health.get: %v (err=%v)", health, err)
	}

	var probeRes map[string]any
	if err := client.Call(ctx, "probe.run", nil, &probeRes); err != nil || probeRes["ok"] != true {
		t.Fatalf("probe.run: %v (err=%v)", probeRes, err)
	}

	var checkRes struct {
		OK       bool   `json:"ok"`
		Repo     string `json:"repo"`
		PR       int    `json:"pr"`
		Reviewed bool   `json:"reviewed"`
		Verdict  string `json:"verdict"`
	}
	if err := client.Call(ctx, "check.run", map[string]any{"repo": "acme/api", "pr": 1}, &checkRes); err != nil {
		t.Fatalf("check.run: %v", err)
	}
	if !checkRes.OK || checkRes.Repo != "acme/api" || checkRes.PR != 1 || !checkRes.Reviewed || checkRes.Verdict != "clean" {
		t.Fatalf("unexpected check.run result: %+v", checkRes)
	}

	var verifyRes map[string]any
	if err := client.Call(ctx, "repo.verify", map[string]any{"repo": "acme/api"}, &verifyRes); err != nil || verifyRes["ok"] != true {
		t.Fatalf("repo.verify: %v (err=%v)", verifyRes, err)
	}

	rotatedVal := "rotated-secret-value-99999"
	var setRes map[string]any
	if err := client.Call(ctx, "secret.set", map[string]any{"name": "rpc-key", "value": rotatedVal}, &setRes); err != nil || setRes["ok"] != true {
		t.Fatalf("secret.set: %v (err=%v)", setRes, err)
	}

	importedVal := "imported-secret-value-88888"
	var impRes map[string]any
	if err := client.Call(ctx, "secret.import", map[string]any{"items": map[string]string{"imp-key": importedVal}}, &impRes); err != nil || impRes["ok"] != true {
		t.Fatalf("secret.import: %v (err=%v)", impRes, err)
	}

	var secStatus struct {
		Secrets []secret.Status `json:"secrets"`
	}
	if err := client.Call(ctx, "secret.status", map[string]any{"names": []string{"pat-tok", "rpc-key", "imp-key", "missing"}}, &secStatus); err != nil {
		t.Fatalf("secret.status: %v", err)
	}
	if len(secStatus.Secrets) != 4 ||
		secStatus.Secrets[0].Readiness != secret.ReadyPresent ||
		secStatus.Secrets[1].Readiness != secret.ReadyPresent ||
		secStatus.Secrets[2].Readiness != secret.ReadyPresent ||
		secStatus.Secrets[3].Readiness != secret.ReadyMissing {
		t.Fatalf("unexpected secret.status: %+v", secStatus.Secrets)
	}

	var logsRes struct {
		Lines []string `json:"lines"`
	}
	if err := client.Call(ctx, "logs.tail", map[string]any{"lines": 20}, &logsRes); err != nil || len(logsRes.Lines) == 0 {
		t.Fatalf("logs.tail: lines=%v err=%v", logsRes.Lines, err)
	}

	// Disallowed and unknown methods must fail with -32601 or -32602 and never leak secret values.
	for _, badMethod := range []string{"secret.get", "secret.export", "unknown.method", ""} {
		var raw any
		callErr := client.Call(ctx, badMethod, map[string]any{"name": "pat-tok"}, &raw)
		if callErr == nil {
			t.Fatalf("expected error for disallowed method %q", badMethod)
		}
		var rpcErr *daemon.RPCError
		if !errors.As(callErr, &rpcErr) || (rpcErr.Code != -32601 && rpcErr.Code != -32602) {
			t.Fatalf("method %q error = %v, want *RPCError with code -32601 or -32602", badMethod, callErr)
		}
		if strings.Contains(callErr.Error(), secretVal) || strings.Contains(callErr.Error(), rotatedVal) || strings.Contains(callErr.Error(), importedVal) {
			t.Fatalf("method %q error leaked secret material", badMethod)
		}
	}

	// Graceful shutdown removes control.sock and releases daemon.lock.
	cancel()
	select {
	case err := <-runErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("daemon.Run shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown")
	}

	if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control.sock not removed on shutdown (err=%v)", err)
	}
	if daemon.IsRunning(rtDir) {
		t.Fatal("daemon.IsRunning = true after shutdown")
	}
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err != nil {
		t.Fatalf("daemon.lock not released on shutdown: %v", err)
	}
	_ = lock.Close()
}

func TestControlSockSecretSyncETagAndNoLeak(t *testing.T) {
	ctx := context.Background()

	t.Run("secret_set_invalidates_etag_without_leaks", func(t *testing.T) {
		base := shortTmpDir(t, "ar-ctl-*")
		rtDir := filepath.Join(base, "rt")
		cfgPath := filepath.Join(base, "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		st := secret.NewMemoryStore()
		sec1 := "gh" + "p_" + strings.Repeat("A9b8C7", 7)
		sec2 := "gh" + "p_" + strings.Repeat("X1y2Z3", 7)
		if err := st.Set(ctx, "pat-tok", []byte(sec1)); err != nil {
			t.Fatalf("store.Set: %v", err)
		}

		fg := newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		fg.etag = `"etag-ctl"`
		fg.notModified = true
		fg.prs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}

		evCh := make(chan daemon.Event, 16)
		d, err := daemon.New(daemon.Options{
			ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: st,
			AvailMemoryMB: func() (int, bool) { return 8192, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) {
				return review.RunResult{Repo: "acme/api", PR: 1, HeadSHA: "sha1", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
			},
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

		dCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- d.Run(dCtx) }()
		waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

		client, err := daemon.Dial(dCtx, rtDir)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = client.Close() }()

		var snap model.StatusSnapshot
		if err := client.Call(dCtx, "tick.run", nil, &snap); err != nil {
			t.Fatalf("tick.run 1: %v", err)
		}
		if err := client.Call(dCtx, "tick.run", nil, &snap); err != nil {
			t.Fatalf("tick.run 2: %v", err)
		}
		fg.mu.Lock()
		was304, inm := fg.lastWas304, fg.lastIfNoneMatch
		fg.mu.Unlock()
		if !was304 || inm != `"etag-ctl"` {
			t.Fatalf("expected 304 before rotation, got was304=%v inm=%q", was304, inm)
		}

		if err := client.Call(dCtx, "secret.set", map[string]any{"name": "pat-tok", "value": sec2}, nil); err != nil {
			t.Fatalf("secret.set rotate: %v", err)
		}
		if err := client.Call(dCtx, "tick.run", nil, &snap); err != nil {
			t.Fatalf("tick.run after secret.set: %v", err)
		}
		fg.mu.Lock()
		was304, inm = fg.lastWas304, fg.lastIfNoneMatch
		fg.mu.Unlock()
		if was304 || inm != "" {
			t.Fatalf("secret.set over control.sock must invalidate ETag: got was304=%v inm=%q", was304, inm)
		}

		if err := client.Call(dCtx, "status.get", nil, &snap); err != nil {
			t.Fatalf("status.get: %v", err)
		}
		rawSnap, _ := json.Marshal(snap)
		var logsRes struct {
			Lines []string `json:"lines"`
		}
		if err := client.Call(dCtx, "logs.tail", map[string]any{"lines": 50}, &logsRes); err != nil {
			t.Fatalf("logs.tail: %v", err)
		}
		joinedLogs := strings.Join(logsRes.Lines, "\n")
		for _, sec := range []string{sec1, sec2} {
			if strings.Contains(string(rawSnap), sec) || strings.Contains(joinedLogs, sec) {
				t.Fatalf("secret leaked in status.get or logs.tail")
			}
		}

		cancel()
		<-done
	})

	if runtime.GOOS != "linux" || !secret.IsTmpfs("/dev/shm") {
		return
	}

	t.Run("tmpfs_rpc_mirrors_to_tmpfs_store", func(t *testing.T) {
		shmRoot, err := os.MkdirTemp("/dev/shm", "ar-ctl-*")
		if err != nil {
			t.Fatalf("MkdirTemp /dev/shm: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shmRoot) })

		rtDir := filepath.Join(shmRoot, "rt")
		ts, err := secret.NewTmpfsStore(rtDir)
		if err != nil {
			t.Fatalf("NewTmpfsStore: %v", err)
		}
		cfgPath := filepath.Join(shortTmpDir(t, "ar-cfg-*"), "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		mem := secret.NewMemoryStore()
		evCh := make(chan daemon.Event, 8)
		d, err := daemon.New(daemon.Options{
			ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: mem,
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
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
		dCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- d.Run(dCtx) }()
		waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

		client, err := daemon.Dial(dCtx, rtDir)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = client.Close() }()

		if err := client.Call(dCtx, "secret.set", map[string]any{"name": "rpc-tmpfs", "value": "tmpfs-val-1"}, nil); err != nil {
			t.Fatalf("secret.set: %v", err)
		}
		if err := client.Call(dCtx, "secret.import", map[string]any{"items": map[string]string{"imp-tmpfs": "tmpfs-val-2"}}, nil); err != nil {
			t.Fatalf("secret.import: %v", err)
		}
		for k, want := range map[string]string{"rpc-tmpfs": "tmpfs-val-1", "imp-tmpfs": "tmpfs-val-2"} {
			if mv, ok := mem.Resolve(ctx, k); !ok || string(mv) != want {
				t.Fatalf("MemoryStore.Resolve(%s) = (%q, %v), want %q", k, string(mv), ok, want)
			}
			if tv, ok := ts.Resolve(ctx, k); !ok || string(tv) != want {
				t.Fatalf("TmpfsStore.Resolve(%s) = (%q, %v), want %q", k, string(tv), ok, want)
			}
		}

		cancel()
		<-done
	})
}

func TestControlSockTickMuSerialization(t *testing.T) {
	ctx := context.Background()
	base := shortTmpDir(t, "ar-ctl-*")
	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "25ms", "sonnet", "acme/api")

	entered := make(chan struct{})
	release := make(chan struct{})
	var firstOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var inFlight, maxInFlight atomic.Int32

	track := func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
	}

	fg := newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.prs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}
	fg.onListOpen = func() {
		track()
		defer inFlight.Add(-1)
		firstOnce.Do(func() {
			close(entered)
			<-release
		})
	}
	fg.onGetPR = func() {
		track()
		defer inFlight.Add(-1)
	}

	evCh := make(chan daemon.Event, 8)
	d, err := daemon.New(daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: secret.NewMemoryStore(),
		AvailMemoryMB: func() (int, bool) { return 8192, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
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

	dCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- d.Run(dCtx) }()
	waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background tick to enter ListOpenPRs")
	}

	conn, err := net.Dial("unix", filepath.Join(rtDir, "control.sock"))
	if err != nil {
		t.Fatalf("Dial unix: %v", err)
	}
	defer func() { _ = conn.Close() }()

	type rpcResp struct {
		ID    int64 `json:"id"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	respCh := make(chan rpcResp, 3)
	readErrCh := make(chan error, 1)
	go func() {
		defer close(respCh)
		dec := json.NewDecoder(conn)
		for i := 0; i < 3; i++ {
			var r rpcResp
			if err := dec.Decode(&r); err != nil {
				readErrCh <- err
				return
			}
			respCh <- r
		}
	}()

	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tick.run"}`,
		`{"jsonrpc":"2.0","id":2,"method":"check.run","params":{"repo":"acme/api","pr":1}}`,
		`{"jsonrpc":"2.0","id":3,"method":"status.get"}`,
	}, "\n") + "\n"
	if _, err := conn.Write([]byte(reqs)); err != nil {
		t.Fatalf("write pipelined requests: %v", err)
	}

	// status.get (id=3) does not acquire tickMu, so receiving it first proves
	// serveConn already decoded and dispatched id=1 and id=2 while tickMu was held.
	statusTimer := time.NewTimer(5 * time.Second)
	defer statusTimer.Stop()
	select {
	case r, ok := <-respCh:
		if !ok {
			t.Fatalf("control.sock read error while tickMu held: %v", <-readErrCh)
		}
		if r.ID != 3 || r.Error != nil {
			t.Fatalf("expected status.get (id=3) first while tickMu was held, got %+v", r)
		}
	case <-statusTimer.C:
		t.Fatal("timed out waiting for status.get while tickMu held")
	}

	// Confirm both tick.run (id=1) and check.run (id=2) are actively blocked on tickMu.
	waitCtx, waitCancel := context.WithTimeout(dCtx, 5*time.Second)
	defer waitCancel()
	stackBuf := make([]byte, 64*1024)
	for {
		select {
		case r, ok := <-respCh:
			if !ok {
				t.Fatalf("control.sock read error while waiting for tickMu contention: %v", <-readErrCh)
			}
			t.Fatalf("rpc id=%d completed prematurely while tickMu was held: %+v", r.ID, r)
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for tick.run and check.run to block on tickMu")
		default:
		}
		var n int
		for {
			n = runtime.Stack(stackBuf, true)
			if n < len(stackBuf) || len(stackBuf) >= 1<<20 {
				break
			}
			stackBuf = make([]byte, len(stackBuf)*2)
		}
		blockedHandle, blockedRunTick := 0, 0
		for _, block := range strings.Split(string(stackBuf[:n]), "\n\n") {
			if !strings.Contains(block, "sync.(*Mutex).Lock") && !strings.Contains(block, "sync.Mutex.Lock") {
				continue
			}
			if strings.Contains(block, "(*Daemon).handle") {
				blockedHandle++
			}
			if strings.Contains(block, "(*Daemon).RunTick") {
				blockedRunTick++
			}
		}
		if blockedHandle >= 2 && blockedRunTick >= 1 {
			break
		}
		runtime.Gosched()
	}

	unblock()

	seen := map[int64]bool{}
	for i := 0; i < 2; i++ {
		rpcTimer := time.NewTimer(5 * time.Second)
		select {
		case r, ok := <-respCh:
			rpcTimer.Stop()
			if !ok {
				t.Fatalf("control.sock read error after release: %v", <-readErrCh)
			}
			if r.Error != nil {
				t.Fatalf("rpc id=%d after release: %+v", r.ID, r.Error)
			}
			seen[r.ID] = true
		case <-rpcTimer.C:
			t.Fatal("timed out waiting for tick.run/check.run after release")
		}
	}
	if !seen[1] || !seen[2] {
		t.Fatalf("missing tick.run/check.run responses: %v", seen)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("maxInFlight = %d, want 1 (tickMu must serialize background tick, tick.run, and check.run)", maxInFlight.Load())
	}

	cancel()
	<-done
}

func TestControlSockAcceptShutdownRace(t *testing.T) {
	for round := 0; round < 5; round++ {
		base := shortTmpDir(t, "ar-race-*")
		rtDir := filepath.Join(base, "rt")
		cfgPath := filepath.Join(base, "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		fg := newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
		evCh := make(chan daemon.Event, 16)
		d, err := daemon.New(daemon.Options{
			ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: secret.NewMemoryStore(),
			AvailMemoryMB: func() (int, bool) { return 8192, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return fg, nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
			OnEvent: func(ev daemon.Event) {
				select {
				case evCh <- ev:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("round %d daemon.New: %v", round, err)
		}

		dCtx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- d.Run(dCtx) }()
		waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

		var stopClients atomic.Bool
		var wg sync.WaitGroup
		clientActive := make(chan struct{}, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var activeOnce sync.Once
				for !stopClients.Load() {
					c, err := daemon.Dial(context.Background(), rtDir)
					if err != nil {
						continue
					}
					var snap model.StatusSnapshot
					callErr := c.Call(context.Background(), "status.get", nil, &snap)
					_ = c.Close()
					if callErr == nil {
						activeOnce.Do(func() { clientActive <- struct{}{} })
					}
				}
			}()
		}

		for i := 0; i < 2; i++ {
			readyTimer := time.NewTimer(5 * time.Second)
			select {
			case <-clientActive:
				readyTimer.Stop()
			case <-readyTimer.C:
				t.Fatalf("round %d timed out waiting for client goroutine %d", round, i)
			}
		}
		cancel()
		if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("round %d daemon.Run error: %v", round, err)
		}
		stopClients.Store(true)
		wg.Wait()
	}
}

func TestClientCloseReadErrRace(t *testing.T) {
	base := shortTmpDir(t, "ar-close-*")
	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

	var blockRPC atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	fg := newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.onListOpen = func() {
		if blockRPC.Load() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
	}

	evCh := make(chan daemon.Event, 16)
	d, err := daemon.New(daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: secret.NewMemoryStore(),
		AvailMemoryMB: func() (int, bool) { return 8192, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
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
	waitForEvent(t, evCh, "daemon.ready", 5*time.Second)
	waitForEvent(t, evCh, "tick.done", 5*time.Second)

	blockRPC.Store(true)
	client, err := daemon.Dial(dCtx, rtDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	callDone := make(chan error, 1)
	go func() {
		var snap model.StatusSnapshot
		callDone <- client.Call(context.Background(), "tick.run", nil, &snap)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tick.run handler to block")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- client.Close() }()

	select {
	case err := <-callDone:
		if err == nil {
			t.Fatal("expected Call to return an error after concurrent Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Call to return after Close")
	}
	<-closeDone

	unblock()
	cancel()
	<-runDone
}

type controlFakeForge struct {
	mu              sync.Mutex
	identity        model.Identity
	prs             []model.PullRequest
	etag            string
	notModified     bool
	reviewsByPR     map[int][]model.Review
	listOpenCalls   int
	lastIfNoneMatch string
	lastWas304      bool
	onListOpen      func()
	onGetPR         func()
}

func newControlFakeForge(id model.Identity) *controlFakeForge {
	return &controlFakeForge{identity: id, reviewsByPR: map[int][]model.Review{}}
}

func (f *controlFakeForge) Name() string                                   { return "github-app" }
func (f *controlFakeForge) WhoAmI(context.Context) (model.Identity, error) { return f.identity, nil }
func (f *controlFakeForge) GitToken(context.Context) (string, error)       { return "tok", nil }
func (f *controlFakeForge) Health(context.Context, string) error           { return nil }
func (f *controlFakeForge) GetCIStatus(context.Context, string, string) (model.CIStatus, error) {
	return model.CIStatus{State: model.CISettled}, nil
}
func (f *controlFakeForge) ListReviewComments(context.Context, string, int) ([]model.Comment, error) {
	return nil, nil
}
func (f *controlFakeForge) ListIssueComments(context.Context, string, int) ([]model.Comment, error) {
	return nil, nil
}
func (f *controlFakeForge) SubmitReview(context.Context, string, int, forge.SubmitReviewRequest) (forge.SubmitReviewResult, error) {
	return forge.SubmitReviewResult{EventPosted: "APPROVE", HTTPStatus: 200}, nil
}
func (f *controlFakeForge) PublishCheckRun(context.Context, string, forge.CheckRunRequest) error {
	return nil
}
func (f *controlFakeForge) OnlyBaseMergesSince(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}
func (f *controlFakeForge) GetPR(_ context.Context, _ string, pr int) (model.PullRequest, error) {
	f.mu.Lock()
	cb := f.onGetPR
	prs := append([]model.PullRequest(nil), f.prs...)
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	for _, p := range prs {
		if p.Number == pr {
			return p, nil
		}
	}
	return model.PullRequest{}, fmt.Errorf("pr %d not found", pr)
}
func (f *controlFakeForge) ListReviews(_ context.Context, _ string, pr int) ([]model.Review, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Review(nil), f.reviewsByPR[pr]...), nil
}
func (f *controlFakeForge) ListOpenPRs(_ context.Context, _ string, _ forge.ListOptions, etag string) (forge.PRListResult, error) {
	f.mu.Lock()
	cb := f.onListOpen
	f.listOpenCalls++
	f.lastIfNoneMatch = etag
	hit304 := f.notModified && etag != "" && etag == f.etag
	f.lastWas304 = hit304
	curETag := f.etag
	prs := append([]model.PullRequest(nil), f.prs...)
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	if hit304 {
		return forge.PRListResult{ETag: curETag, NotModified: true}, nil
	}
	return forge.PRListResult{PRs: prs, ETag: curETag}, nil
}

func shortTmpDir(t *testing.T, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", pattern)
	if err != nil {
		t.Fatalf("MkdirTemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func prepFakeBwrapIfNeeded(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return
	}
	binDir := t.TempDir()
	bwrapPath := filepath.Join(binDir, "bwrap")
	script := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = \"--\" ]; then shift; break; fi\n  shift\ndone\nif [ \"${4:-}\" = \"bwrap-probe\" ]; then\n  exit 0\nfi\nexec \"$@\"\n"
	if err := os.WriteFile(bwrapPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bwrap: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestControlSockHealthIncludesTrackersAndLatchedHarnesses(t *testing.T) {
	ctx, base := context.Background(), shortTmpDir(t, "ar-hlth-*")
	rtDir, binDir := filepath.Join(base, "rt"), t.TempDir()
	_ = os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\necho '2.1.0'\n"), 0o755)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	patTok, claudeTok := "gh"+"p_"+strings.Repeat("H1j2K3", 7), "sk-"+"ant-"+strings.Repeat("C4d5E6", 5)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"bot","type":"User"}`))
		case "/graphql":
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"octocat"}}}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(base, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte(fmt.Sprintf("version: 2\ninterval: \"1h\"\nsecrets:\n  mode: ram\n  runtime_dir: %q\nauth:\n  pat:\n    kind: github-pat\n    token_secret: pat-tok\n    base_url: %q\n  claude:\n    kind: claude-code\n    token_secret: claude-tok\ndefaults:\n  forge: github\n  forge_auth: pat\n  tracker: github-issues\n  harness: claude-code\n  harness_auth: claude\n  model: sonnet\nrepos:\n  - repo: acme/api\n", rtDir, srv.URL)), 0o600)
	st := secret.NewMemoryStore()
	_ = st.Import(ctx, map[string][]byte{"pat-tok": []byte(patTok), "claude-tok": []byte(claudeTok)})
	if err := harness.LatchFault(rtDir, "claude-code", "sonnet", harness.CredKey("claude-tok", st), "401 expired "+claudeTok, st.Scrubber()); err != nil {
		t.Fatalf("LatchFault: %v", err)
	}
	_, _, dCtx, stop := startTestDaemon(t, daemon.Options{ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: st, AvailMemoryMB: func() (int, bool) { return 8192, true }})
	defer stop()
	c, err := daemon.Dial(dCtx, rtDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = c.Close() }()

	var health struct {
		OK      bool            `json:"ok"`
		Secrets []secret.Status `json:"secrets"`
		Forges  []struct {
			Profile string
			OK      bool
		} `json:"forges"`
		Trackers []struct {
			Profile, Kind string
			OK            bool
		} `json:"trackers"`
		Harnesses []struct {
			Profile, Kind, Model, Error string
			OK, Faulted                 bool
		} `json:"harnesses"`
	}
	if err := c.Call(dCtx, "health.get", nil, &health); err != nil {
		t.Fatalf("health.get: %v", err)
	}
	if !health.OK || len(health.Secrets) < 2 || len(health.Forges) != 1 || !health.Forges[0].OK || len(health.Trackers) != 1 || health.Trackers[0].Kind != "github-issues" || !health.Trackers[0].OK {
		t.Fatalf("unexpected health.get payload: %+v", health)
	}
	if len(health.Harnesses) != 1 || health.Harnesses[0].Profile != "claude" || !health.Harnesses[0].Faulted || health.Harnesses[0].OK || strings.Contains(health.Harnesses[0].Error, claudeTok) {
		t.Fatalf("expected faulted scrubbed harness, got %+v", health.Harnesses)
	}
}

func TestControlSockAsyncTickRun(t *testing.T) {
	base := shortTmpDir(t, "ar-atick-*")
	rtDir, cfgPath := filepath.Join(base, "rt"), filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

	var blockTick atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	fg := newControlFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.onListOpen = func() {
		if blockTick.Load() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
	}
	_, evCh, dCtx, stop := startTestDaemon(t, daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: secret.NewMemoryStore(), AvailMemoryMB: func() (int, bool) { return 8192, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
	})
	defer func() { releaseOnce.Do(func() { close(release) }); stop() }()
	waitForEvent(t, evCh, "tick.done", 5*time.Second)

	blockTick.Store(true)
	c, err := daemon.Dial(dCtx, rtDir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	callCtx, callCancel := context.WithTimeout(dCtx, 500*time.Millisecond)
	defer callCancel()
	var res map[string]any
	if err := c.Call(callCtx, "tick.run", map[string]any{"wait": false}, &res); err != nil {
		t.Fatalf("async tick.run failed: %v", err)
	}
	if triggered, _ := res["triggered"].(bool); !triggered {
		t.Fatalf("expected triggered=true immediately, got %+v", res)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("async tick.run did not trigger tick execution")
	}
	releaseOnce.Do(func() { close(release) })
	waitForEvent(t, evCh, "tick.done", 5*time.Second)
}
