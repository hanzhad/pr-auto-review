package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const daemonUsage = "Usage: auto-review daemon [--config <path>] [--runtime-dir <dir>] [--interval <dur>] [--vps-secrets] [--json]\n"

type ContainerCapOptions struct {
	InsideContainer func() bool
	HasCapSetUID    func() bool
}

func ParseCapEffSetUID(status string) bool {
	for _, line := range strings.Split(status, "\n") {
		if k, v, ok := strings.Cut(line, "CapEff:"); ok && k == "" {
			capEff, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			return err == nil && (capEff&0xc0) == 0xc0
		}
	}
	return false
}

func (c ContainerCapOptions) missingSetUID() bool {
	inFn, capFn := c.InsideContainer, c.HasCapSetUID
	if inFn == nil {
		inFn = defaultInsideContainer
	}
	if capFn == nil {
		capFn = defaultHasCapSetUID
	}
	return inFn() && !capFn()
}

func defaultInsideContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	for _, p := range []string{"/proc/1/cgroup", "/proc/self/cgroup"} {
		if raw, err := os.ReadFile(p); err == nil {
			s := strings.ToLower(string(raw))
			for _, tok := range []string{"/docker/", "/docker-", "/kubepods", "/containerd", "/libpod", "/lxc/", "/podman", "/crio"} {
				if strings.Contains(s, tok) {
					return true
				}
			}
		}
	}
	return false
}

func defaultHasCapSetUID() bool {
	raw, err := os.ReadFile("/proc/self/status")
	return err == nil && ParseCapEffSetUID(string(raw))
}

func callDaemon(rtDir string, timeout time.Duration, method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), cmp.Or(timeout, 30*time.Second))
	defer cancel()
	c, err := daemon.Dial(ctx, rtDir)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return c.Call(ctx, method, params, out)
}

func resolveProbeRuntimeDir() string {
	rtDir := config.DefaultRuntimeDir()
	if daemon.IsRunning(rtDir) {
		return rtDir
	}
	if cfgPath, explicit, err := config.ResolvePath(""); err == nil {
		if cfg, err := config.LoadOrDefault(cfgPath, explicit); err == nil && cfg.Secrets.RuntimeDir != "" {
			return cfg.Secrets.RuntimeDir
		}
	}
	return rtDir
}

func RunDaemon(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return RunDaemonContext(ctx, args, stdout, stderr)
}

func RunDaemonContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		_, _ = io.WriteString(stdout, daemonUsage)
		return 0
	}
	vals, bools, _, cfgPath, explicit, err := parseRepoCmd(args, []string{"--config", "--runtime-dir", "--interval"}, []string{"--json", "--vps-secrets"}, 0)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	var iv time.Duration
	if vals["--interval"] != "" {
		iv, err = time.ParseDuration(vals["--interval"])
		if err != nil || iv <= 0 {
			return emitCLIResult(args, stdout, stderr, nil, "", nil, fmt.Errorf("invalid --interval %q", vals["--interval"]))
		}
	}
	if rt := vals["--runtime-dir"]; rt != "" {
		if err := secret.EnsureRuntimeDir(rt); err != nil {
			return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
		}
	}
	opts := daemon.Options{
		ConfigPath:     cfgPath,
		ConfigExplicit: explicit,
		RuntimeDir:     vals["--runtime-dir"],
		Interval:       iv,
		VPSMode:        bools["--vps-secrets"],
	}
	if HasJSONFlag(args) {
		opts.EventWriter = stdout
	} else {
		opts.OnEvent = func(ev daemon.Event) {
			if ev.Error != "" {
				_, _ = fmt.Fprintf(stdout, "%s\t%s\t%s\n", ev.At, ev.Event, ev.Error)
			} else {
				_, _ = fmt.Fprintf(stdout, "%s\t%s\n", ev.At, ev.Event)
			}
		}
	}
	d, err := daemon.New(opts)
	if err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	if err := d.Run(ctx); err != nil {
		return emitCLIResult(args, stdout, stderr, nil, "", nil, err)
	}
	return 0
}
