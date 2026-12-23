package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func withUpgradeDispatchHooks(t *testing.T, inside bool, fn func([]string, string, string, io.Writer, io.Writer) int) {
	t.Helper()
	origInside := insideContainerFn
	origUpgrade := runUpgradeFn
	insideContainerFn = func() bool { return inside }
	if fn != nil {
		runUpgradeFn = fn
	}
	t.Cleanup(func() {
		insideContainerFn = origInside
		runUpgradeFn = origUpgrade
	})
}

func TestUpgradeDispatchRejectsExplicitLocal(t *testing.T) {
	called := false
	withUpgradeDispatchHooks(t, false, func(_ []string, _, _ string, _, _ io.Writer) int {
		called = true
		return 0
	})
	var out, errBuf bytes.Buffer
	code := run([]string{"--local=true", "upgrade", "--help"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 {
		t.Fatalf("exit=%d, want 1 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
	}
	if called {
		t.Fatal("runUpgradeFn must not be called with explicit --local=true")
	}
}

func TestUpgradeDispatchIgnoresLocalEnvVar(t *testing.T) {
	t.Setenv("AUTO_REVIEW_LOCAL", "1")
	withUpgradeDispatchHooks(t, false, nil)
	var out, errBuf bytes.Buffer
	code := run([]string{"upgrade", "--help"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "upgrade") {
		t.Fatalf("expected upgrade help output, got %q", out.String())
	}
}

func TestUpgradeDispatchRejectsInsideContainer(t *testing.T) {
	called := false
	withUpgradeDispatchHooks(t, true, func(_ []string, _, _ string, _, _ io.Writer) int {
		called = true
		return 0
	})
	var out, errBuf bytes.Buffer
	code := run([]string{"upgrade", "--check"}, strings.NewReader(""), &out, &errBuf)
	if code != 1 {
		t.Fatalf("exit=%d, want 1 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
	}
	if called {
		t.Fatal("runUpgradeFn must not be called inside a container")
	}
}

func TestUpgradeDispatchForwardsContainer(t *testing.T) {
	t.Run("flag", func(t *testing.T) {
		var gotContainer string
		var gotArgs []string
		withUpgradeDispatchHooks(t, false, func(args []string, container, _ string, _, _ io.Writer) int {
			gotArgs = append([]string(nil), args...)
			gotContainer = container
			return 0
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"--container", "my-review", "upgrade", "--check"}, strings.NewReader(""), &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit=%d, want 0 (stderr=%s)", code, errBuf.String())
		}
		if gotContainer != "my-review" || strings.Join(gotArgs, " ") != "--check" {
			t.Fatalf("got container=%q args=%v, want my-review [--check]", gotContainer, gotArgs)
		}
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("AUTO_REVIEW_CONTAINER", "env-review")
		var gotContainer string
		withUpgradeDispatchHooks(t, false, func(_ []string, container, _ string, _, _ io.Writer) int {
			gotContainer = container
			return 0
		})
		var out, errBuf bytes.Buffer
		code := run([]string{"upgrade", "--check"}, strings.NewReader(""), &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit=%d, want 0 (stderr=%s)", code, errBuf.String())
		}
		if gotContainer != "env-review" {
			t.Fatalf("got container=%q, want env-review", gotContainer)
		}
	})
}
