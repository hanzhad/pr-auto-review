package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func TestDaemonLockUnlinkAndOrphanCleanup(t *testing.T) {
	base := shortTmpDir(t, "ar-dlock-*")
	rtDir := filepath.Join(base, "rt")
	matRoot := filepath.Join(base, "mat-root")
	cloneRoot := filepath.Join(base, "clones")
	wtRoot := filepath.Join(cloneRoot, ".worktrees")
	orphanWT := filepath.Join(wtRoot, "auto-review-wt-42-stale")
	orphanWTFile := filepath.Join(orphanWT, "wt", "nested.txt")
	validRepo := filepath.Join(cloneRoot, "acme", "api")
	validRepoFile := filepath.Join(validRepo, "README.md")
	if err := os.MkdirAll(filepath.Join(rtDir, "material", "orphan-1"), 0o700); err != nil {
		t.Fatalf("mkdir orphan material: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "material", "orphan-1", "x.txt"), []byte("1"), 0o600); err != nil {
		t.Fatalf("write orphan material file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(rtDir, "worktree", "orphan-2"), 0o700); err != nil {
		t.Fatalf("mkdir orphan worktree: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(matRoot, "auto-review-material.stale"), 0o755); err != nil {
		t.Fatalf("mkdir stale material root dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(orphanWTFile), 0o700); err != nil {
		t.Fatalf("mkdir orphan clone worktree: %v", err)
	}
	if err := os.WriteFile(orphanWTFile, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write orphan clone worktree file: %v", err)
	}
	if err := os.MkdirAll(validRepo, 0o700); err != nil {
		t.Fatalf("mkdir valid repo: %v", err)
	}
	if err := os.WriteFile(validRepoFile, []byte("keep\n"), 0o600); err != nil {
		t.Fatalf("write valid repo file: %v", err)
	}
	if err := os.Chmod(rtDir, 0o700); err != nil {
		t.Fatalf("chmod rtDir: %v", err)
	}
	// Stale control.sock and preserved cursor before daemon #1 starts.
	staleSock := filepath.Join(rtDir, "control.sock")
	if err := os.WriteFile(staleSock, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale control.sock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "cursor"), []byte("0\n"), 0o600); err != nil {
		t.Fatalf("write cursor: %v", err)
	}

	cfgPath := filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

	evCh := make(chan daemon.Event, 16)
	opts := daemon.Options{
		ConfigPath:     cfgPath,
		ConfigExplicit: true,
		RuntimeDir:     rtDir,
		MaterialRoot:   matRoot,
		CloneRoot:      cloneRoot,
		Store:          secret.NewMemoryStore(),
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
		},
		ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
		OnEvent: func(ev daemon.Event) {
			select {
			case evCh <- ev:
			default:
			}
		},
	}
	d1, err := daemon.New(opts)
	if err != nil {
		t.Fatalf("daemon.New(1): %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- d1.Run(ctx1) }()
	waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

	// Stale control.sock was unlinked after acquiring daemon.lock.
	if data, err := os.ReadFile(staleSock); err == nil && string(data) == "stale" {
		t.Fatalf("stale control.sock was not unlinked on startup")
	}
	// Orphan directories removed; cursor preserved.
	for _, p := range []string{
		filepath.Join(rtDir, "material", "orphan-1"),
		filepath.Join(rtDir, "worktree", "orphan-2"),
		filepath.Join(matRoot, "auto-review-material.stale"),
		orphanWT,
	} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected orphan %q removed on startup, stat err=%v", p, err)
		}
	}
	if info, err := os.Lstat(wtRoot); err != nil || !info.IsDir() {
		t.Fatalf("expected worktree root %q preserved on startup, info=%v err=%v", wtRoot, info, err)
	}
	if _, err := os.Lstat(validRepoFile); err != nil {
		t.Fatalf("expected valid cloned repo %q preserved on startup: %v", validRepoFile, err)
	}
	if _, err := os.Lstat(filepath.Join(rtDir, "cursor")); err != nil {
		t.Fatalf("expected valid cursor preserved: %v", err)
	}

	// Verify d1's live control.sock works before d2 attempts startup.
	c1, err := daemon.Dial(ctx1, rtDir)
	if err != nil {
		t.Fatalf("daemon.Dial before d2: %v", err)
	}
	var snap model.StatusSnapshot
	if err := c1.Call(ctx1, "status.get", nil, &snap); err != nil {
		_ = c1.Close()
		t.Fatalf("status.get before d2: %v", err)
	}
	_ = c1.Close()

	// Second daemon must fail on daemon.lock WITHOUT unlinking or breaking active control.sock.
	opts2 := opts
	opts2.OnEvent = nil
	d2, err := daemon.New(opts2)
	if err == nil {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		err = d2.Run(ctx2)
		cancel2()
	}
	if err == nil {
		t.Fatal("expected second daemon startup to fail while daemon.lock is held")
	}

	c2, err := daemon.Dial(ctx1, rtDir)
	if err != nil {
		t.Fatalf("active control.sock broken after d2 failed: %v", err)
	}
	if err := c2.Call(ctx1, "status.get", nil, &snap); err != nil {
		_ = c2.Close()
		t.Fatalf("status.get after d2 failed: %v", err)
	}
	_ = c2.Close()

	// Graceful shutdown removes control.sock and releases daemon.lock.
	cancel1()
	select {
	case err := <-done1:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("daemon.Run shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown")
	}
	waitForEvent(t, evCh, "daemon.stop", 2*time.Second)

	if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control.sock not removed on shutdown (err=%v)", err)
	}
	lock, err := scheduler.AcquireDaemonLock(rtDir)
	if err != nil {
		t.Fatalf("daemon.lock not released on shutdown: %v", err)
	}
	_ = lock.Close()
}

func TestDaemonStaleUnixSocketUnlinkAndSymlinkReject(t *testing.T) {
	t.Run("unlinks_real_stale_unix_socket", func(t *testing.T) {
		sockBase := shortTmpDir(t, "ar-sock-*")

		rtDir := filepath.Join(sockBase, "rt")
		if err := os.MkdirAll(rtDir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		staleSock := filepath.Join(rtDir, "control.sock")
		ln, err := net.Listen("unix", staleSock)
		if err != nil {
			t.Fatalf("net.Listen unix: %v", err)
		}
		if ul, ok := ln.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		_ = ln.Close()
		if info, err := os.Lstat(staleSock); err != nil || info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("expected stale unix socket before Run, info=%v err=%v", info, err)
		}

		cfgPath := filepath.Join(sockBase, "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		evCh := make(chan daemon.Event, 8)
		d, err := daemon.New(daemon.Options{
			ConfigPath:     cfgPath,
			ConfigExplicit: true,
			RuntimeDir:     rtDir,
			Store:          secret.NewMemoryStore(),
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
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

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx) }()
		waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

		info, err := os.Lstat(staleSock)
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected live 0600 unix socket replacing stale socket, info=%v err=%v", info, err)
		}
		c, err := daemon.Dial(ctx, rtDir)
		if err != nil {
			t.Fatalf("daemon.Dial after replacing stale socket: %v", err)
		}
		var snap model.StatusSnapshot
		if err := c.Call(ctx, "status.get", nil, &snap); err != nil {
			_ = c.Close()
			t.Fatalf("status.get after replacing stale socket: %v", err)
		}
		_ = c.Close()

		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("daemon.Run shutdown error: %v", err)
		}
	})

	t.Run("rejects_symlink_control_sock_without_removing", func(t *testing.T) {
		base := t.TempDir()
		rtDir := filepath.Join(base, "rt")
		if err := os.MkdirAll(rtDir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		decoy := filepath.Join(base, "decoy")
		if err := os.WriteFile(decoy, []byte("keep"), 0o600); err != nil {
			t.Fatalf("WriteFile decoy: %v", err)
		}
		sockPath := filepath.Join(rtDir, "control.sock")
		if err := os.Symlink(decoy, sockPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		cfgPath := filepath.Join(base, "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		d, err := daemon.New(daemon.Options{
			ConfigPath:     cfgPath,
			ConfigExplicit: true,
			RuntimeDir:     rtDir,
			Store:          secret.NewMemoryStore(),
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
		})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := d.Run(ctx); err == nil {
			t.Fatal("expected daemon.Run to fail when control.sock is a symlink")
		}
		info, err := os.Lstat(sockPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink control.sock should remain intact on rejection, info=%v err=%v", info, err)
		}
	})
}

func TestDaemonTmpfsSecretHydrationAndSync(t *testing.T) {
	ctx := context.Background()

	// Non-tmpfs runtime_dir updates MemoryStore only and never writes secrets to disk.
	t.Run("non_tmpfs_memory_only", func(t *testing.T) {
		base := t.TempDir()
		rtDir := filepath.Join(base, "rt")
		cfgPath := filepath.Join(base, "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		mem := secret.NewMemoryStore()
		evCh := make(chan daemon.Event, 8)
		d, err := daemon.New(daemon.Options{
			ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: mem,
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
			OnEvent:    func(ev daemon.Event) { evCh <- ev },
		})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		dCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- d.Run(dCtx) }()
		waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

		if err := d.SetSecret(dCtx, "pat-tok", []byte("mem-only-alpha")); err != nil {
			t.Fatalf("SetSecret: %v", err)
		}
		if err := d.ImportSecrets(dCtx, map[string][]byte{"imp-tok": []byte("mem-only-beta")}); err != nil {
			t.Fatalf("ImportSecrets: %v", err)
		}
		if v, ok := mem.Resolve(ctx, "pat-tok"); !ok || string(v) != "mem-only-alpha" {
			t.Fatalf("MemoryStore.Resolve(pat-tok) = (%q, %v), want mem-only-alpha", string(v), ok)
		}
		if v, ok := mem.Resolve(ctx, "imp-tok"); !ok || string(v) != "mem-only-beta" {
			t.Fatalf("MemoryStore.Resolve(imp-tok) = (%q, %v), want mem-only-beta", string(v), ok)
		}
		if _, err := os.Lstat(filepath.Join(rtDir, "secrets")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("secrets dir must not be created on non-tmpfs host disk (err=%v)", err)
		}

		cancel()
		<-done
	})

	if runtime.GOOS != "linux" || !secret.IsTmpfs("/dev/shm") {
		return
	}

	// Tmpfs runtime_dir hydrates MemoryStore on startup and mirrors SetSecret/ImportSecrets to TmpfsStore.
	t.Run("tmpfs_hydrates_and_mirrors", func(t *testing.T) {
		shmRoot, err := os.MkdirTemp("/dev/shm", "ar-d-*")
		if err != nil {
			t.Fatalf("MkdirTemp /dev/shm: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shmRoot) })

		rtDir := filepath.Join(shmRoot, "rt")
		ts, err := secret.NewTmpfsStore(rtDir)
		if err != nil {
			t.Fatalf("NewTmpfsStore: %v", err)
		}
		if err := ts.Set(ctx, "pat-tok", []byte("preseeded-tmpfs-token")); err != nil {
			t.Fatalf("TmpfsStore.Set: %v", err)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		mem := secret.NewMemoryStore()
		evCh := make(chan daemon.Event, 8)
		d, err := daemon.New(daemon.Options{
			ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: mem,
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
			},
			ReviewFunc: func(context.Context, review.RunRequest) (review.RunResult, error) { return review.RunResult{}, nil },
			OnEvent:    func(ev daemon.Event) { evCh <- ev },
		})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		dCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- d.Run(dCtx) }()
		waitForEvent(t, evCh, "daemon.ready", 5*time.Second)

		if v, ok := mem.Resolve(ctx, "pat-tok"); !ok || string(v) != "preseeded-tmpfs-token" {
			t.Fatalf("MemoryStore not hydrated from tmpfs: got (%q, %v)", string(v), ok)
		}

		if err := d.SetSecret(dCtx, "new-tok", []byte("mirrored-set-val")); err != nil {
			t.Fatalf("SetSecret: %v", err)
		}
		if err := d.ImportSecrets(dCtx, map[string][]byte{"imp-tok": []byte("mirrored-imp-val")}); err != nil {
			t.Fatalf("ImportSecrets: %v", err)
		}

		for name, want := range map[string]string{"new-tok": "mirrored-set-val", "imp-tok": "mirrored-imp-val"} {
			if mv, ok := mem.Resolve(ctx, name); !ok || string(mv) != want {
				t.Fatalf("MemoryStore.Resolve(%s) = (%q, %v), want %q", name, string(mv), ok, want)
			}
			if tv, ok := ts.Resolve(ctx, name); !ok || string(tv) != want {
				t.Fatalf("TmpfsStore.Resolve(%s) = (%q, %v), want %q", name, string(tv), ok, want)
			}
		}

		cancel()
		<-done
	})
}

func TestDaemonConfigReloadETagInvalidationAndEvents(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

	st := secret.NewMemoryStore()
	secretVal := "gh" + "p_" + strings.Repeat("Z9y8X7", 7)
	if err := st.Set(ctx, "pat-tok", []byte(secretVal)); err != nil {
		t.Fatalf("store.Set: %v", err)
	}

	fg := newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.ETag = `"etag-1"`
	fg.NotModified = true
	fg.PRs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}

	var mu sync.Mutex
	var modelsSeen []string
	var evBuf syncBuffer
	evCh := make(chan daemon.Event, 32)

	d, err := daemon.New(daemon.Options{
		ConfigPath:     cfgPath,
		ConfigExplicit: true,
		RuntimeDir:     rtDir,
		Store:          st,
		AvailMemoryMB:  func() (int, bool) { return 8192, true },
		ForgeFactory: func(_ context.Context, cfg model.Config, _ model.RepoConfig, _ secret.Store) (forge.Forge, error) {
			mu.Lock()
			modelsSeen = append(modelsSeen, cfg.Defaults.Model)
			mu.Unlock()
			return fg, nil
		},
		ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1", Verdict: model.Verdict{Kind: model.VerdictClean}}, nil
		},
		EventWriter: &evBuf,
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

	// Ensure at least one poll completes, then verify next unchanged tick uses ETag 304.
	if _, err := d.RunTick(dCtx); err != nil {
		t.Fatalf("RunTick 1: %v", err)
	}
	if _, err := d.RunTick(dCtx); err != nil {
		t.Fatalf("RunTick 2: %v", err)
	}
	fg.Mu.Lock()
	was304, inm := fg.LastWas304, fg.LastIfNoneMatch
	fg.Mu.Unlock()
	if !was304 || inm != `"etag-1"` {
		t.Fatalf("expected 304 with If-None-Match=\"etag-1\", got was304=%v inm=%q", was304, inm)
	}

	// Valid config reload (defaults.model -> opus) invalidates ETag and applies updated model.
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "opus", "acme/api")
	if _, err := d.RunTick(dCtx); err != nil {
		t.Fatalf("RunTick after valid reload: %v", err)
	}
	fg.Mu.Lock()
	was304, inm = fg.LastWas304, fg.LastIfNoneMatch
	fg.Mu.Unlock()
	if was304 || inm != "" {
		t.Fatalf("config change must invalidate ETag: got was304=%v inm=%q", was304, inm)
	}
	mu.Lock()
	lastModel := ""
	if len(modelsSeen) > 0 {
		lastModel = modelsSeen[len(modelsSeen)-1]
	}
	mu.Unlock()
	if lastModel != "opus" {
		t.Fatalf("expected reloaded model opus, got %q (seen=%v)", lastModel, modelsSeen)
	}

	// Secret rotation via SetSecret invalidates ETag on next poll.
	rotatedSecret := "gh" + "p_" + strings.Repeat("Q2w3E4", 7)
	if err := d.SetSecret(dCtx, "pat-tok", []byte(rotatedSecret)); err != nil {
		t.Fatalf("SetSecret rotate: %v", err)
	}
	if _, err := d.RunTick(dCtx); err != nil {
		t.Fatalf("RunTick after secret rotation: %v", err)
	}
	fg.Mu.Lock()
	was304, inm = fg.LastWas304, fg.LastIfNoneMatch
	fg.Mu.Unlock()
	if was304 || inm != "" {
		t.Fatalf("secret rotation must invalidate ETag: got was304=%v inm=%q", was304, inm)
	}

	// Invalid config reload keeps previous valid config running, records tick_errors["_global"], and scrubs logs/events.
	badYAML := "version: 2\nunknown_" + rotatedSecret + ": 1\n"
	if err := os.WriteFile(cfgPath, []byte(badYAML), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
	fg.Mu.Lock()
	callsBeforeBad := fg.ListCalls
	fg.Mu.Unlock()
	snap, err := d.RunTick(dCtx)
	if err != nil {
		t.Fatalf("RunTick on invalid config reload: %v", err)
	}
	fg.Mu.Lock()
	callsAfterBad := fg.ListCalls
	fg.Mu.Unlock()
	if callsAfterBad <= callsBeforeBad {
		t.Fatalf("expected previous valid config to keep polling on invalid reload")
	}
	globalErr, ok := snap.TickErrors["_global"]
	if !ok || globalErr.Reason == "" {
		t.Fatalf("expected tick_errors[_global] recorded, got %+v", snap.TickErrors)
	}
	if strings.Contains(globalErr.Reason, rotatedSecret) {
		t.Fatalf("tick_errors[_global] leaked secret")
	}
	diskSnap, err := scheduler.ReadStatus(rtDir)
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	if _, ok := diskSnap.TickErrors["_global"]; !ok {
		t.Fatalf("status.json missing tick_errors[_global]: %+v", diskSnap.TickErrors)
	}

	logReader, err := daemon.NewRotatingLog(rtDir, 0)
	if err != nil {
		t.Fatalf("NewRotatingLog: %v", err)
	}
	logLines, err := logReader.Tail(50)
	_ = logReader.Close()
	if err != nil || len(logLines) == 0 {
		t.Fatalf("expected daemon.log lines after reload error, got lines=%v err=%v", logLines, err)
	}
	for _, line := range logLines {
		if strings.Contains(line, rotatedSecret) || strings.Contains(line, secretVal) {
			t.Fatalf("daemon.log leaked secret")
		}
	}

	// Restoring valid config clears tick_errors["_global"].
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "opus", "acme/api")
	snap, err = d.RunTick(dCtx)
	if err != nil {
		t.Fatalf("RunTick after restoring config: %v", err)
	}
	if _, ok := snap.TickErrors["_global"]; ok {
		t.Fatalf("expected tick_errors[_global] cleared after valid reload, got %+v", snap.TickErrors)
	}

	cancel()
	<-done

	rawEvents := evBuf.String()
	if strings.Contains(rawEvents, secretVal) || strings.Contains(rawEvents, rotatedSecret) {
		t.Fatalf("NDJSON event stream leaked secret")
	}
	seenEvents := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(rawEvents), "\n") {
		if line == "" {
			continue
		}
		var ev daemon.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		seenEvents[ev.Event] = true
	}
	for _, want := range []string{"daemon.ready", "tick.start", "tick.done", "config.reload_error", "daemon.stop"} {
		if !seenEvents[want] {
			t.Fatalf("missing expected NDJSON event %q in %v", want, seenEvents)
		}
	}
}

func TestDaemonTickMuSerialization(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	rtDir := filepath.Join(base, "rt")
	cfgPath := filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "25ms", "sonnet", "acme/api")

	entered := make(chan struct{})
	release := make(chan struct{})
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	var callNum, inFlight, maxInFlight atomic.Int32
	var release1Once, release2Once sync.Once
	unblock1 := func() { release1Once.Do(func() { close(release) }) }
	unblock2 := func() { release2Once.Do(func() { close(release2) }) }
	t.Cleanup(func() { unblock1(); unblock2() })

	fg := newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.PRs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}
	fg.OnListOpen = func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		switch callNum.Add(1) {
		case 1:
			close(entered)
			<-release
		case 2:
			close(entered2)
			<-release2
		}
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

	tick1Done := make(chan error, 1)
	tick2Done := make(chan error, 1)
	go func() {
		_, err := d.RunTick(dCtx)
		tick1Done <- err
	}()
	go func() {
		_, err := d.RunTick(dCtx)
		tick2Done <- err
	}()
	waitBlockedRunTicks := func(want int, guardEntered <-chan struct{}, desc string) {
		t.Helper()
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		defer waitCancel()
		buf := make([]byte, 64*1024)
		for {
			select {
			case <-guardEntered:
				t.Fatalf("concurrent tick entered ListOpenPRs prematurely while %s", desc)
			case err := <-tick1Done:
				t.Fatalf("RunTick 1 finished prematurely while %s (err=%v)", desc, err)
			case err := <-tick2Done:
				t.Fatalf("RunTick 2 finished prematurely while %s (err=%v)", desc, err)
			case <-waitCtx.Done():
				t.Fatalf("timed out waiting for %d RunTick goroutine(s) to block on tickMu while %s", want, desc)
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
			blocked := 0
			for _, block := range strings.Split(string(buf[:n]), "\n\n") {
				if strings.Contains(block, "(*Daemon).RunTick") &&
					(strings.Contains(block, "sync.(*Mutex).Lock") || strings.Contains(block, "sync.Mutex.Lock")) {
					blocked++
				}
			}
			if blocked >= want {
				return
			}
			runtime.Gosched()
		}
	}

	// Both RunTick goroutines must block on tickMu while background tick holds release1.
	waitBlockedRunTicks(2, entered2, "background tick held tickMu")

	unblock1()

	timer2 := time.NewTimer(5 * time.Second)
	defer timer2.Stop()
	select {
	case <-entered2:
	case <-timer2.C:
		t.Fatal("timed out waiting for second tick to enter ListOpenPRs")
	}
	waitBlockedRunTicks(1, nil, "second tick held tickMu")

	unblock2()
	if err := <-tick1Done; err != nil {
		t.Fatalf("RunTick 1 after release: %v", err)
	}
	if err := <-tick2Done; err != nil {
		t.Fatalf("RunTick 2 after release: %v", err)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("maxInFlight = %d, want 1 (tickMu must serialize background tick and RunTick calls)", maxInFlight.Load())
	}

	cancel()
	<-done
}

func TestDaemonLogCloseRace(t *testing.T) {
	for round := 0; round < 5; round++ {
		base := t.TempDir()
		rtDir := filepath.Join(base, "rt")
		cfgPath := filepath.Join(base, "config.yaml")
		writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")

		evCh := make(chan daemon.Event, 16)
		d, err := daemon.New(daemon.Options{
			ConfigPath:     cfgPath,
			ConfigExplicit: true,
			RuntimeDir:     rtDir,
			Store:          secret.NewMemoryStore(),
			AvailMemoryMB:  func() (int, bool) { return 8192, true },
			ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
				return newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true}), nil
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

		var stopTicks atomic.Bool
		firstTick := make(chan struct{})
		var firstOnce sync.Once
		tickDone := make(chan struct{})
		go func() {
			defer close(tickDone)
			for !stopTicks.Load() {
				_, _ = d.RunTick(context.Background())
				firstOnce.Do(func() { close(firstTick) })
			}
		}()

		timer := time.NewTimer(5 * time.Second)
		select {
		case <-firstTick:
			timer.Stop()
		case <-timer.C:
			t.Fatalf("round %d timed out waiting for first RunTick", round)
		}
		cancel()
		<-runDone
		stopTicks.Store(true)
		<-tickDone
	}
}

func newDaemonFakeForge(id model.Identity) *forgetest.FakeForge {
	fg := forgetest.NewFakeForge(id)
	fg.DefaultCI = model.CISettled
	return fg
}

func writeTestConfigYAML(t *testing.T, path, rtDir, interval, modelName, repo string) {
	t.Helper()
	yaml := fmt.Sprintf(`version: 2
interval: %q
concurrency: 2
slots_per_tick: 2
secrets:
  mode: ram
  runtime_dir: %q
auth:
  pat:
    kind: github-pat
    token_secret: pat-tok
  claude:
    kind: claude-code
defaults:
  forge: github
  forge_auth: pat
  tracker: github-issues
  harness: claude-code
  harness_auth: claude
  model: %q
repos:
  - repo: %q
`, interval, rtDir, modelName, repo)
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func waitForEvent(t *testing.T, ch <-chan daemon.Event, name string, timeout time.Duration) daemon.Event {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-ch:
			if ev.Event == name {
				return ev
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for daemon event %q", name)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startTestDaemon(t *testing.T, opts daemon.Options) (*daemon.Daemon, chan daemon.Event, context.Context, func()) {
	t.Helper()
	evCh := make(chan daemon.Event, 24)
	opts.OnEvent = func(ev daemon.Event) {
		select {
		case evCh <- ev:
		default:
		}
	}
	d, err := daemon.New(opts)
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	dCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(dCtx) }()
	waitForEvent(t, evCh, "daemon.ready", 5*time.Second)
	return d, evCh, dCtx, func() { cancel(); <-done }
}

func TestDaemonReloadAndRotationPreserveMalformedCap(t *testing.T) {
	ctx, base := context.Background(), shortTmpDir(t, "ar-cap-*")
	rtDir, cfgPath := filepath.Join(base, "rt"), filepath.Join(base, "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")
	st := secret.NewMemoryStore()
	_ = st.Set(ctx, "pat-tok", []byte("gh"+"p_"+strings.Repeat("M1n2O3", 7)))
	fg := newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.ETag, fg.NotModified = `"etag-cap"`, true
	fg.PRs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}

	var calls atomic.Int32
	d, evCh, dCtx, stop := startTestDaemon(t, daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: st, AvailMemoryMB: func() (int, bool) { return 8192, true },
		ForgeFactory: func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error) {
			return fg, nil
		},
		ReviewFunc: func(_ context.Context, req review.RunRequest) (review.RunResult, error) {
			calls.Add(1)
			return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1"}, fmt.Errorf("%w: bad", review.ErrMalformedVerdict)
		},
	})
	defer stop()
	waitForEvent(t, evCh, "tick.done", 5*time.Second)
	if snap2, err := d.RunTick(dCtx); err != nil || calls.Load() != 2 || snap2.RecentResults["acme/api#1"].Attempts != 2 {
		t.Fatalf("before reload: err=%v calls=%d rr=%+v", err, calls.Load(), snap2.RecentResults["acme/api#1"])
	}
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "opus", "acme/api")
	if _, err := d.RunTick(dCtx); err != nil || fg.LastIfNoneMatch != "" || calls.Load() != 2 {
		t.Fatalf("config reload: err=%v inm=%q calls=%d", err, fg.LastIfNoneMatch, calls.Load())
	}
	_ = d.SetSecret(dCtx, "pat-tok", []byte("gh"+"p_"+strings.Repeat("R4t5Y6", 7)))
	if _, err := d.RunTick(dCtx); err != nil || fg.LastIfNoneMatch != "" || calls.Load() != 2 {
		t.Fatalf("secret rotation: err=%v inm=%q calls=%d", err, fg.LastIfNoneMatch, calls.Load())
	}
}

func TestDaemonTmpfsStoreMirrorsReviewAndForgeWrites(t *testing.T) {
	if runtime.GOOS != "linux" || !secret.IsTmpfs("/dev/shm") {
		return
	}
	ctx := context.Background()
	shmRoot, err := os.MkdirTemp("/dev/shm", "ar-dmir-*")
	if err != nil {
		t.Fatalf("MkdirTemp /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shmRoot) })
	rtDir := filepath.Join(shmRoot, "rt")
	ts, err := secret.NewTmpfsStore(rtDir)
	if err != nil {
		t.Fatalf("NewTmpfsStore: %v", err)
	}
	_ = ts.Set(ctx, "agy-oauth", []byte("initial-agy-oauth-token"))
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	writeTestConfigYAML(t, cfgPath, rtDir, "1h", "sonnet", "acme/api")
	fg := newDaemonFakeForge(model.Identity{Login: "bot[bot]", IsApp: true})
	fg.PRs = []model.PullRequest{{Number: 1, Author: "dev", HeadSHA: "sha1", HeadRef: "f/1", BaseRef: "v2"}}

	var forgeStore secret.Store
	_, evCh, _, stop := startTestDaemon(t, daemon.Options{
		ConfigPath: cfgPath, ConfigExplicit: true, RuntimeDir: rtDir, Store: secret.NewMemoryStore(), AvailMemoryMB: func() (int, bool) { return 8192, true },
		ForgeFactory: func(_ context.Context, _ model.Config, _ model.RepoConfig, st secret.Store) (forge.Forge, error) {
			forgeStore = st
			return fg, nil
		},
		ReviewFunc: func(rCtx context.Context, req review.RunRequest) (review.RunResult, error) {
			err := req.Store.Set(rCtx, "agy-oauth", []byte("refreshed-agy-oauth-token"))
			return review.RunResult{Repo: req.Repo, PR: req.PR, HeadSHA: "sha1", Verdict: model.Verdict{Kind: model.VerdictClean}}, err
		},
	})
	defer stop()
	waitForEvent(t, evCh, "tick.done", 5*time.Second)

	if v, ok := ts.Resolve(ctx, "agy-oauth"); !ok || string(v) != "refreshed-agy-oauth-token" {
		t.Fatalf("TmpfsStore missing ReviewFunc writeback: (%q, %v)", string(v), ok)
	}
	if err := forgeStore.Set(ctx, "pat-tok", []byte("refreshed-pat-token")); err != nil {
		t.Fatalf("forgeStore.Set: %v", err)
	}
	if v, ok := ts.Resolve(ctx, "pat-tok"); !ok || string(v) != "refreshed-pat-token" {
		t.Fatalf("TmpfsStore missing ForgeFactory writeback: (%q, %v)", string(v), ok)
	}
}
