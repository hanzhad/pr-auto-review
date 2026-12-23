package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/hostproxy"
	"github.com/hanzhad/pr-auto-review/internal/secret"
	"github.com/hanzhad/pr-auto-review/internal/upgrade"
)

const (
	defaultDrainTimeout = 10 * time.Minute
	upgradeUsageText    = `Usage:
  auto-review upgrade [flags]

Flags:
  --check, --dry-run       Check for an available upgrade without changing anything
  --version <vX.Y.Z>       Target a specific release version
  --container-only         Upgrade only the container image
  --cli-only               Upgrade only the host CLI binary
  --force                  Reinstall even when already at the target version
  --drain-timeout <dur>    Maximum time to wait for active reviews to drain (default: 10m)
  --json                   Emit machine-readable JSON output
  --help, -h               Show this help text
`
)

type containerUpgraderIface interface {
	Plan(ctx context.Context, opts upgrade.ContainerUpgradeOptions) (upgrade.ContainerUpgradeResult, error)
	Execute(ctx context.Context, opts upgrade.ContainerUpgradeOptions) (upgrade.ContainerUpgradeResult, error)
}

// UpgradeReport is the JSON output envelope for auto-review upgrade.
type UpgradeReport struct {
	OK             bool                            `json:"ok"`
	Check          bool                            `json:"check"`
	TargetVersion  string                          `json:"target_version,omitempty"`
	ImageTag       string                          `json:"image_tag,omitempty"`
	Container      *upgrade.ContainerUpgradeResult `json:"container,omitempty"`
	CLI            *upgrade.BinaryUpdateResult     `json:"cli,omitempty"`
	MissingSecrets []string                        `json:"missing_secrets,omitempty"`
	SecretsMode    string                          `json:"secrets_mode,omitempty"`
	Error          string                          `json:"error,omitempty"`
	ErrorCode      string                          `json:"error_code,omitempty"`
}

// UpgradeDeps injects dependencies for auto-review upgrade orchestration.
type UpgradeDeps struct {
	Lock      upgrade.HostLock
	Resolver  upgrade.ReleaseResolver
	Container containerUpgraderIface
	Binary    upgrade.BinaryUpdater
	GOOS      string
	GOARCH    string
}

type upgradeOptions struct {
	check         bool
	version       string
	containerOnly bool
	cliOnly       bool
	force         bool
	wantJSON      bool
	drainTimeout  time.Duration
}

// RunUpgrade executes auto-review upgrade with default production dependencies.
func RunUpgrade(args []string, container, hostVersion string, stdout, stderr io.Writer) int {
	return RunUpgradeWithDeps(args, container, hostVersion, stdout, stderr, defaultUpgradeDeps())
}

// RunUpgradeWithDeps executes auto-review upgrade using the supplied dependencies.
func RunUpgradeWithDeps(args []string, container, hostVersion string, stdout, stderr io.Writer, deps UpgradeDeps) int {
	wantJSON := HasJSONFlag(args)
	opts, showHelp, err := parseUpgradeFlags(args)
	if showHelp {
		_, _ = io.WriteString(stdout, upgradeUsageText)
		return 0
	}
	if err != nil {
		rep := UpgradeReport{OK: false, Error: scrubUpgradeError(err.Error())}
		emitUpgradeReport(wantJSON, stdout, stderr, rep)
		return 1
	}

	if err := validateUpgradeOptions(opts, &container); err != nil {
		rep := UpgradeReport{
			OK:        false,
			Check:     opts.check,
			Error:     scrubUpgradeError(err.Error()),
			ErrorCode: extractUpgradeErrorCode(err),
		}
		emitUpgradeReport(opts.wantJSON, stdout, stderr, rep)
		return 1
	}

	deps = fillUpgradeDeps(deps)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rep := UpgradeReport{Check: opts.check}
	if !opts.check {
		lease, err := deps.Lock.Acquire(ctx)
		if err != nil {
			return failUpgradeReport(opts.wantJSON, stdout, stderr, rep, err)
		}
		defer func() { _ = lease.Release() }()
	}

	rel, err := deps.Resolver.Resolve(ctx, upgrade.ResolveRequest{
		TargetVersion:   opts.version,
		Platform:        upgrade.Platform{GOOS: deps.GOOS, GOARCH: deps.GOARCH},
		SkipBinaryAsset: opts.containerOnly,
	})
	if err != nil {
		return failUpgradeReport(opts.wantJSON, stdout, stderr, rep, err)
	}
	rep.TargetVersion = rel.Tag
	rep.ImageTag = rel.ImageTag

	if !opts.cliOnly {
		cOpts := upgrade.ContainerUpgradeOptions{
			ContainerName:   container,
			Target:          rel,
			ExplicitVersion: opts.version != "",
			Force:           opts.force,
			DrainTimeout:    opts.drainTimeout,
		}
		var cRes upgrade.ContainerUpgradeResult
		if opts.check {
			cRes, err = deps.Container.Plan(ctx, cOpts)
		} else {
			cRes, err = deps.Container.Execute(ctx, cOpts)
		}
		rep.Container = &cRes
		rep.SecretsMode = cRes.SecretsMode
		if len(cRes.MissingSecrets) > 0 {
			rep.MissingSecrets = append([]string(nil), cRes.MissingSecrets...)
		}
		if err != nil || cRes.Status == "rolled_back" || cRes.Status == "failed" {
			if err == nil {
				err = fmt.Errorf("container upgrade ended with status %s", cRes.Status)
			}
			return failUpgradeReport(opts.wantJSON, stdout, stderr, rep, err)
		}
	}

	if !opts.containerOnly {
		bRes, err := deps.Binary.Update(ctx, upgrade.BinaryUpdateRequest{
			Release:         rel,
			CurrentVersion:  hostVersion,
			Force:           opts.force,
			ExplicitVersion: opts.version != "",
			DryRun:          opts.check,
		})
		if err != nil {
			return failUpgradeReport(opts.wantJSON, stdout, stderr, rep, err)
		}
		rep.CLI = &bRes
	}

	rep.OK = true
	emitUpgradeReport(opts.wantJSON, stdout, stderr, rep)
	return 0
}

func parseUpgradeFlags(args []string) (upgradeOptions, bool, error) {
	opts := upgradeOptions{drainTimeout: defaultDrainTimeout}
	var dryRun bool
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.check, "check", false, "check without mutating")
	fs.BoolVar(&dryRun, "dry-run", false, "alias for --check")
	fs.StringVar(&opts.version, "version", "", "target version tag")
	fs.BoolVar(&opts.containerOnly, "container-only", false, "upgrade only container")
	fs.BoolVar(&opts.cliOnly, "cli-only", false, "upgrade only host CLI")
	fs.BoolVar(&opts.force, "force", false, "force reinstall")
	fs.BoolVar(&opts.wantJSON, "json", false, "emit JSON output")
	fs.DurationVar(&opts.drainTimeout, "drain-timeout", defaultDrainTimeout, "drain timeout")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, true, nil
		}
		return opts, false, err
	}
	if fs.NArg() > 0 {
		return opts, false, fmt.Errorf("unexpected argument: %s", fs.Arg(0))
	}
	opts.check = opts.check || dryRun
	return opts, false, nil
}

func validateUpgradeOptions(opts upgradeOptions, container *string) error {
	if opts.containerOnly && opts.cliOnly {
		return errors.New("--container-only and --cli-only cannot be used together")
	}
	if opts.drainTimeout <= 0 {
		return errors.New("--drain-timeout must be greater than zero")
	}
	if opts.version != "" {
		if _, err := upgrade.ParseStrictVersion(opts.version); err != nil {
			return err
		}
	}
	if *container == "" {
		*container = hostproxy.DefaultContainerName
	}
	if !opts.cliOnly {
		if err := hostproxy.ValidateContainerName(*container); err != nil {
			return err
		}
	}
	return nil
}

func defaultReleaseResolver(getenv func(string) string) *upgrade.GitHubReleaseResolver {
	token := strings.TrimSpace(getenv("GITHUB_TOKEN"))
	sc := secret.NewScrubber()
	if token != "" {
		sc.Add([]byte(token))
	}
	return &upgrade.GitHubReleaseResolver{
		Token:    token,
		Scrubber: sc,
	}
}

func defaultUpgradeDeps() UpgradeDeps {
	return UpgradeDeps{
		Lock:      upgrade.NewFileLock(defaultUpgradeLockPath()),
		Resolver:  defaultReleaseResolver(os.Getenv),
		Container: &upgrade.ContainerUpgrader{},
		Binary:    &upgrade.AtomicBinaryUpdater{},
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
	}
}

func fillUpgradeDeps(deps UpgradeDeps) UpgradeDeps {
	if deps.Lock == nil {
		deps.Lock = upgrade.NewFileLock(defaultUpgradeLockPath())
	}
	if deps.Resolver == nil {
		deps.Resolver = defaultReleaseResolver(os.Getenv)
	}
	if deps.Container == nil {
		deps.Container = &upgrade.ContainerUpgrader{}
	}
	if deps.Binary == nil {
		deps.Binary = &upgrade.AtomicBinaryUpdater{}
	}
	if deps.GOOS == "" {
		deps.GOOS = runtime.GOOS
	}
	if deps.GOARCH == "" {
		deps.GOARCH = runtime.GOARCH
	}
	return deps
}

func defaultUpgradeLockPath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "auto-review", "upgrade.lock")
}

func extractUpgradeErrorCode(err error) string {
	var ue *upgrade.UpgradeError
	if errors.As(err, &ue) {
		return ue.Code
	}
	return ""
}

func scrubUpgradeError(msg string) string {
	sc := secret.NewScrubber()
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		sc.Add([]byte(token))
	}
	return sc.Scrub(msg)
}

func failUpgradeReport(wantJSON bool, stdout, stderr io.Writer, rep UpgradeReport, err error) int {
	rep.OK = false
	rep.Error = scrubUpgradeError(err.Error())
	rep.ErrorCode = extractUpgradeErrorCode(err)
	emitUpgradeReport(wantJSON, stdout, stderr, rep)
	return 1
}

func emitUpgradeReport(wantJSON bool, stdout, stderr io.Writer, rep UpgradeReport) {
	if wantJSON {
		WriteJSON(stdout, rep)
		return
	}
	if rep.TargetVersion != "" {
		action := "upgrade"
		if rep.Check {
			action = "upgrade check"
		}
		fmt.Fprintf(stdout, "%s target: %s (image tag %s)\n", action, rep.TargetVersion, rep.ImageTag)
	}
	if rep.Container != nil {
		fmt.Fprintf(stdout, "container %s: %s\n", rep.Container.Container, rep.Container.Status)
	}
	if rep.CLI != nil {
		fmt.Fprintf(stdout, "cli: %s (%s -> %s, updated=%t)\n", rep.CLI.Action, rep.CLI.FromVersion, rep.CLI.ToVersion, rep.CLI.Updated)
	}
	if rep.SecretsMode != "" {
		fmt.Fprintf(stdout, "secrets mode: %s\n", rep.SecretsMode)
	}
	if len(rep.MissingSecrets) > 0 {
		fmt.Fprintf(stdout, "missing secrets: %s\n", strings.Join(rep.MissingSecrets, ", "))
	}
	if !rep.OK && rep.Error != "" {
		fmt.Fprintf(stderr, "error: %s\n", rep.Error)
	}
}
