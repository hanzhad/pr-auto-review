package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/upgrade"
)

type fakeLockLease struct {
	released int
}

func (l *fakeLockLease) Path() string { return "/tmp/fake-upgrade.lock" }
func (l *fakeLockLease) Release() error {
	l.released++
	return nil
}

type fakeHostLock struct {
	order *[]string
	calls int
	err   error
	lease *fakeLockLease
}

func (l *fakeHostLock) Acquire(context.Context) (upgrade.LockLease, error) {
	l.calls++
	if l.order != nil {
		*l.order = append(*l.order, "lock.acquire")
	}
	if l.err != nil {
		return nil, l.err
	}
	if l.lease == nil {
		l.lease = &fakeLockLease{}
	}
	return l.lease, nil
}

type fakeReleaseResolver struct {
	order   *[]string
	calls   int
	lastReq upgrade.ResolveRequest
	rel     upgrade.ReleaseInfo
	err     error
}

func (r *fakeReleaseResolver) Resolve(_ context.Context, req upgrade.ResolveRequest) (upgrade.ReleaseInfo, error) {
	r.calls++
	r.lastReq = req
	if r.order != nil {
		*r.order = append(*r.order, "resolve")
	}
	if r.err != nil {
		return upgrade.ReleaseInfo{}, r.err
	}
	return r.rel, nil
}

type fakeContainerUpgrader struct {
	order     *[]string
	planCalls int
	execCalls int
	lastOpts  upgrade.ContainerUpgradeOptions
	planRes   upgrade.ContainerUpgradeResult
	planErr   error
	execRes   upgrade.ContainerUpgradeResult
	execErr   error
}

func (c *fakeContainerUpgrader) Plan(_ context.Context, opts upgrade.ContainerUpgradeOptions) (upgrade.ContainerUpgradeResult, error) {
	c.planCalls++
	c.lastOpts = opts
	if c.order != nil {
		*c.order = append(*c.order, "container.plan")
	}
	return c.planRes, c.planErr
}

func (c *fakeContainerUpgrader) Execute(_ context.Context, opts upgrade.ContainerUpgradeOptions) (upgrade.ContainerUpgradeResult, error) {
	c.execCalls++
	c.lastOpts = opts
	if c.order != nil {
		*c.order = append(*c.order, "container.execute")
	}
	return c.execRes, c.execErr
}

type fakeBinaryUpdater struct {
	order   *[]string
	calls   int
	lastReq upgrade.BinaryUpdateRequest
	res     upgrade.BinaryUpdateResult
	err     error
}

func (b *fakeBinaryUpdater) Update(_ context.Context, req upgrade.BinaryUpdateRequest) (upgrade.BinaryUpdateResult, error) {
	b.calls++
	b.lastReq = req
	if b.order != nil {
		*b.order = append(*b.order, "binary.update")
	}
	return b.res, b.err
}

func sampleRelease(tag string) upgrade.ReleaseInfo {
	ver, _ := upgrade.ParseStrictVersion(tag)
	return upgrade.ReleaseInfo{
		Tag:      ver.Tag(),
		Version:  ver,
		ImageTag: ver.Canonical(),
		BinaryAsset: upgrade.AssetInfo{
			Name:        "auto-review-linux-amd64",
			DownloadURL: "https://example.invalid/auto-review-linux-amd64",
			Size:        1024,
		},
		ChecksumAsset: upgrade.AssetInfo{
			Name:        "SHA256SUMS",
			DownloadURL: "https://example.invalid/SHA256SUMS",
			Size:        128,
		},
	}
}

func decodeUpgradeReport(t *testing.T, buf *bytes.Buffer) UpgradeReport {
	t.Helper()
	var rep UpgradeReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("invalid JSON output %q: %v", buf.String(), err)
	}
	return rep
}

func TestRunUpgradeFlagsAndValidation(t *testing.T) {
	t.Run("help", func(t *testing.T) {
		for _, flag := range []string{"--help", "-h"} {
			var out, errBuf bytes.Buffer
			code := RunUpgradeWithDeps([]string{flag}, "auto-review", "v2.0.0", &out, &errBuf, UpgradeDeps{})
			if code != 0 {
				t.Fatalf("%s exit=%d stderr=%s", flag, code, errBuf.String())
			}
			if !strings.Contains(out.String(), "upgrade") || !strings.Contains(out.String(), "--drain-timeout") {
				t.Fatalf("%s usage missing expected flags: %q", flag, out.String())
			}
		}
	})

	rejected := []struct {
		name      string
		container string
		args      []string
	}{
		{name: "unknown flag", container: "auto-review", args: []string{"--bogus"}},
		{name: "container-only and cli-only", container: "auto-review", args: []string{"--container-only", "--cli-only"}},
		{name: "invalid drain timeout", container: "auto-review", args: []string{"--drain-timeout", "nope"}},
		{name: "zero drain timeout", container: "auto-review", args: []string{"--drain-timeout", "0s"}},
		{name: "invalid version", container: "auto-review", args: []string{"--version", "2.1.0"}},
		{name: "invalid container name", container: "../bad", args: []string{"--check"}},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			lock := &fakeHostLock{}
			res := &fakeReleaseResolver{rel: sampleRelease("v2.1.0")}
			cont := &fakeContainerUpgrader{}
			bin := &fakeBinaryUpdater{}
			code := RunUpgradeWithDeps(tc.args, tc.container, "v2.0.0", &out, &errBuf, UpgradeDeps{
				Lock:      lock,
				Resolver:  res,
				Container: cont,
				Binary:    bin,
			})
			if code != 1 {
				t.Fatalf("exit=%d, want 1 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
			}
			if lock.calls != 0 || res.calls != 0 || cont.planCalls != 0 || cont.execCalls != 0 || bin.calls != 0 {
				t.Fatalf("expected no side effects, got lock=%d res=%d plan=%d exec=%d bin=%d", lock.calls, res.calls, cont.planCalls, cont.execCalls, bin.calls)
			}
		})
	}

	t.Run("flags forwarded", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		lock := &fakeHostLock{}
		res := &fakeReleaseResolver{rel: sampleRelease("v2.2.0")}
		cont := &fakeContainerUpgrader{
			execRes: upgrade.ContainerUpgradeResult{Status: "upgraded", Container: "my-ar", TargetVersion: "v2.2.0", TargetImage: "ghcr.io/hanzhad/pr-auto-review:2.2.0"},
		}
		bin := &fakeBinaryUpdater{
			res: upgrade.BinaryUpdateResult{Action: upgrade.ActionUpgrade, Updated: true, FromVersion: "v2.0.0", ToVersion: "v2.2.0"},
		}
		code := RunUpgradeWithDeps(
			[]string{"--version", "v2.2.0", "--force", "--drain-timeout", "2m30s", "--json"},
			"my-ar",
			"v2.0.0",
			&out,
			&errBuf,
			UpgradeDeps{Lock: lock, Resolver: res, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64"},
		)
		if code != 0 {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
		}
		if res.lastReq.TargetVersion != "v2.2.0" {
			t.Fatalf("TargetVersion=%q, want v2.2.0", res.lastReq.TargetVersion)
		}
		if !cont.lastOpts.Force || !cont.lastOpts.ExplicitVersion || cont.lastOpts.DrainTimeout != 150*time.Second {
			t.Fatalf("unexpected container opts: %+v", cont.lastOpts)
		}
		if !bin.lastReq.Force || !bin.lastReq.ExplicitVersion || bin.lastReq.DryRun {
			t.Fatalf("unexpected binary opts: %+v", bin.lastReq)
		}
	})
}

func TestRunUpgradeCheckAndDryRun(t *testing.T) {
	for _, flag := range []string{"--check", "--dry-run"} {
		t.Run(flag, func(t *testing.T) {
			var order []string
			var out, errBuf bytes.Buffer
			lock := &fakeHostLock{order: &order}
			res := &fakeReleaseResolver{order: &order, rel: sampleRelease("v2.4.0")}
			cont := &fakeContainerUpgrader{
				order:   &order,
				planRes: upgrade.ContainerUpgradeResult{Status: "checked", Container: "auto-review", TargetVersion: "v2.4.0", TargetImage: "ghcr.io/hanzhad/pr-auto-review:2.4.0"},
			}
			bin := &fakeBinaryUpdater{
				order: &order,
				res:   upgrade.BinaryUpdateResult{Action: upgrade.ActionUpgrade, Updated: false, FromVersion: "v2.0.0", ToVersion: "v2.4.0"},
			}
			code := RunUpgradeWithDeps(
				[]string{flag, "--json"},
				"auto-review",
				"v2.0.0",
				&out,
				&errBuf,
				UpgradeDeps{Lock: lock, Resolver: res, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64"},
			)
			if code != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
			}
			if lock.calls != 0 {
				t.Fatalf("lock.calls=%d, want 0 in check mode", lock.calls)
			}
			if res.calls != 1 || cont.planCalls != 1 || cont.execCalls != 0 || bin.calls != 1 {
				t.Fatalf("unexpected calls: res=%d plan=%d exec=%d bin=%d", res.calls, cont.planCalls, cont.execCalls, bin.calls)
			}
			if !bin.lastReq.DryRun {
				t.Fatal("expected BinaryUpdateRequest.DryRun=true")
			}
			rep := decodeUpgradeReport(t, &out)
			if !rep.OK || !rep.Check || rep.TargetVersion != "v2.4.0" || rep.ImageTag != "2.4.0" {
				t.Fatalf("unexpected report: %+v", rep)
			}
			if rep.Container == nil || rep.Container.Status != "checked" {
				t.Fatalf("unexpected container report: %+v", rep.Container)
			}
			if rep.CLI == nil || rep.CLI.Updated {
				t.Fatalf("unexpected cli report: %+v", rep.CLI)
			}
		})
	}
}

func TestRunUpgradeFullRAMAndVPSModes(t *testing.T) {
	t.Run("ram mode reports missing secrets without values", func(t *testing.T) {
		var order []string
		lease := &fakeLockLease{}
		lock := &fakeHostLock{order: &order, lease: lease}
		res := &fakeReleaseResolver{order: &order, rel: sampleRelease("v2.4.0")}
		cont := &fakeContainerUpgrader{
			order: &order,
			execRes: upgrade.ContainerUpgradeResult{
				Status:         "upgraded",
				Container:      "auto-review",
				TargetVersion:  "v2.4.0",
				TargetImage:    "ghcr.io/hanzhad/pr-auto-review:2.4.0",
				SecretsMode:    "ram",
				MissingSecrets: []string{"GEMINI_API_KEY", "GITHUB_TOKEN"},
			},
		}
		bin := &fakeBinaryUpdater{
			order: &order,
			res:   upgrade.BinaryUpdateResult{Action: upgrade.ActionUpgrade, Updated: true, FromVersion: "v2.0.0", ToVersion: "v2.4.0"},
		}

		var jsonOut, jsonErr bytes.Buffer
		code := RunUpgradeWithDeps([]string{"--json"}, "auto-review", "v2.0.0", &jsonOut, &jsonErr, UpgradeDeps{
			Lock: lock, Resolver: res, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64",
		})
		if code != 0 {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, jsonOut.String(), jsonErr.String())
		}
		if lease.released != 1 {
			t.Fatalf("lease.released=%d, want 1", lease.released)
		}
		if res.lastReq.SkipBinaryAsset {
			t.Fatal("expected SkipBinaryAsset=false on full upgrade")
		}
		wantOrder := strings.Join([]string{"lock.acquire", "resolve", "container.execute", "binary.update"}, ",")
		if got := strings.Join(order, ","); got != wantOrder {
			t.Fatalf("order=%s, want %s", got, wantOrder)
		}
		rep := decodeUpgradeReport(t, &jsonOut)
		if !rep.OK || rep.Check || rep.SecretsMode != "ram" {
			t.Fatalf("unexpected report: %+v", rep)
		}
		if len(rep.MissingSecrets) != 2 || rep.MissingSecrets[0] != "GEMINI_API_KEY" || rep.MissingSecrets[1] != "GITHUB_TOKEN" {
			t.Fatalf("unexpected missing_secrets: %v", rep.MissingSecrets)
		}

		var textOut, textErr bytes.Buffer
		code = RunUpgradeWithDeps(nil, "auto-review", "v2.0.0", &textOut, &textErr, UpgradeDeps{
			Lock: &fakeHostLock{}, Resolver: &fakeReleaseResolver{rel: sampleRelease("v2.4.0")}, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64",
		})
		if code != 0 {
			t.Fatalf("text exit=%d stderr=%s", code, textErr.String())
		}
		if !strings.Contains(textOut.String(), "GEMINI_API_KEY") || !strings.Contains(textOut.String(), "GITHUB_TOKEN") {
			t.Fatalf("text output missing secret names: %q", textOut.String())
		}
	})

	t.Run("vps mode ready with no missing secrets", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := RunUpgradeWithDeps([]string{"--json"}, "auto-review", "v2.0.0", &out, &errBuf, UpgradeDeps{
			Lock:     &fakeHostLock{},
			Resolver: &fakeReleaseResolver{rel: sampleRelease("v2.4.0")},
			Container: &fakeContainerUpgrader{
				execRes: upgrade.ContainerUpgradeResult{
					Status:        "upgraded",
					Container:     "auto-review",
					TargetVersion: "v2.4.0",
					TargetImage:   "ghcr.io/hanzhad/pr-auto-review:2.4.0",
					SecretsMode:   "vps",
				},
			},
			Binary: &fakeBinaryUpdater{
				res: upgrade.BinaryUpdateResult{Action: upgrade.ActionUpgrade, Updated: true, FromVersion: "v2.0.0", ToVersion: "v2.4.0"},
			},
			GOOS:   "linux",
			GOARCH: "amd64",
		})
		if code != 0 {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
		}
		rep := decodeUpgradeReport(t, &out)
		if !rep.OK || rep.SecretsMode != "vps" || len(rep.MissingSecrets) != 0 {
			t.Fatalf("unexpected vps report: %+v", rep)
		}
	})
}

func TestRunUpgradeContainerFailureAbortsBeforeBinary(t *testing.T) {
	for _, status := range []string{"rolled_back", "failed"} {
		t.Run(status, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			bin := &fakeBinaryUpdater{}
			cont := &fakeContainerUpgrader{
				execRes: upgrade.ContainerUpgradeResult{
					Status:         status,
					Container:      "auto-review",
					TargetVersion:  "v2.4.0",
					TargetImage:    "ghcr.io/hanzhad/pr-auto-review:2.4.0",
					RolledBack:     status == "rolled_back",
					SecretsMode:    "ram",
					MissingSecrets: []string{"GITHUB_TOKEN"},
				},
				execErr: upgrade.ErrProbeFailed,
			}
			code := RunUpgradeWithDeps([]string{"--json"}, "auto-review", "v2.0.0", &out, &errBuf, UpgradeDeps{
				Lock:      &fakeHostLock{},
				Resolver:  &fakeReleaseResolver{rel: sampleRelease("v2.4.0")},
				Container: cont,
				Binary:    bin,
				GOOS:      "linux",
				GOARCH:    "amd64",
			})
			if code != 1 {
				t.Fatalf("exit=%d, want 1 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
			}
			if bin.calls != 0 {
				t.Fatalf("bin.calls=%d, want 0 after container %s", bin.calls, status)
			}
			rep := decodeUpgradeReport(t, &out)
			if rep.OK || rep.Container == nil || rep.Container.Status != status {
				t.Fatalf("unexpected report: %+v", rep)
			}
			if rep.ErrorCode != upgrade.ErrProbeFailed.Code {
				t.Fatalf("error_code=%q, want %q", rep.ErrorCode, upgrade.ErrProbeFailed.Code)
			}
			if rep.SecretsMode != "ram" || len(rep.MissingSecrets) != 1 || rep.MissingSecrets[0] != "GITHUB_TOKEN" {
				t.Fatalf("expected missing_secrets preserved after rollback, got mode=%q secrets=%v", rep.SecretsMode, rep.MissingSecrets)
			}
		})
	}
}

func TestRunUpgradeScopedModes(t *testing.T) {
	t.Run("container-only skips binary asset and updater", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		res := &fakeReleaseResolver{rel: sampleRelease("v2.4.0")}
		cont := &fakeContainerUpgrader{
			execRes: upgrade.ContainerUpgradeResult{Status: "upgraded", Container: "auto-review", TargetVersion: "v2.4.0", TargetImage: "ghcr.io/hanzhad/pr-auto-review:2.4.0"},
		}
		bin := &fakeBinaryUpdater{}
		code := RunUpgradeWithDeps([]string{"--container-only", "--json"}, "auto-review", "v2.0.0", &out, &errBuf, UpgradeDeps{
			Lock: &fakeHostLock{}, Resolver: res, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64",
		})
		if code != 0 {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
		}
		if !res.lastReq.SkipBinaryAsset {
			t.Fatal("expected SkipBinaryAsset=true for --container-only")
		}
		if cont.execCalls != 1 || bin.calls != 0 {
			t.Fatalf("calls: exec=%d bin=%d, want 1/0", cont.execCalls, bin.calls)
		}
	})

	t.Run("cli-only skips container completely", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		res := &fakeReleaseResolver{rel: sampleRelease("v2.4.0")}
		cont := &fakeContainerUpgrader{}
		bin := &fakeBinaryUpdater{
			res: upgrade.BinaryUpdateResult{Action: upgrade.ActionUpgrade, Updated: true, FromVersion: "v2.0.0", ToVersion: "v2.4.0"},
		}
		code := RunUpgradeWithDeps([]string{"--cli-only", "--json"}, "auto-review", "v2.0.0", &out, &errBuf, UpgradeDeps{
			Lock: &fakeHostLock{}, Resolver: res, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64",
		})
		if code != 0 {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
		}
		if res.lastReq.SkipBinaryAsset {
			t.Fatal("expected SkipBinaryAsset=false for --cli-only")
		}
		if cont.planCalls != 0 || cont.execCalls != 0 || bin.calls != 1 {
			t.Fatalf("calls: plan=%d exec=%d bin=%d, want 0/0/1", cont.planCalls, cont.execCalls, bin.calls)
		}
	})
}

func TestRunUpgradeLockContention(t *testing.T) {
	var out, errBuf bytes.Buffer
	lock := &fakeHostLock{err: errors.Join(upgrade.ErrUpgradeLocked, errors.New("pid 42"))}
	res := &fakeReleaseResolver{rel: sampleRelease("v2.4.0")}
	cont := &fakeContainerUpgrader{}
	bin := &fakeBinaryUpdater{}
	code := RunUpgradeWithDeps([]string{"--json"}, "auto-review", "v2.0.0", &out, &errBuf, UpgradeDeps{
		Lock: lock, Resolver: res, Container: cont, Binary: bin, GOOS: "linux", GOARCH: "amd64",
	})
	if code != 1 {
		t.Fatalf("exit=%d, want 1 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
	}
	if res.calls != 0 || cont.planCalls != 0 || cont.execCalls != 0 || bin.calls != 0 {
		t.Fatalf("expected fail-fast before resolve, got res=%d plan=%d exec=%d bin=%d", res.calls, cont.planCalls, cont.execCalls, bin.calls)
	}
	rep := decodeUpgradeReport(t, &out)
	if rep.OK || rep.ErrorCode != upgrade.ErrUpgradeLocked.Code {
		t.Fatalf("unexpected report: %+v", rep)
	}
}
