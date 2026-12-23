package hostproxy

import (
	"reflect"
	"testing"
)

func mapGetenv(env map[string]string) func(string) string {
	return func(k string) string {
		if env == nil {
			return ""
		}
		return env[k]
	}
}

func TestParseHostFlagsContainerBeforeAndAfterSubcommand(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantName string
		wantRest []string
	}{
		{
			name:     "separate flag before subcommand",
			args:     []string{"--container", "my-rev", "status", "--json"},
			wantName: "my-rev",
			wantRest: []string{"status", "--json"},
		},
		{
			name:     "equals flag before subcommand",
			args:     []string{"--container=my-rev-2", "health"},
			wantName: "my-rev-2",
			wantRest: []string{"health"},
		},
		{
			name:     "separate flag after subcommand",
			args:     []string{"status", "--container", "after-box", "--json"},
			wantName: "after-box",
			wantRest: []string{"status", "--json"},
		},
		{
			name:     "equals flag after subcommand",
			args:     []string{"check", "--repo", "owner/repo", "--container=box.1"},
			wantName: "box.1",
			wantRest: []string{"check", "--repo", "owner/repo"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags, rest, err := ParseHostFlags(tc.args, mapGetenv(nil))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if flags.Container != tc.wantName || !flags.ContainerExplicit {
				t.Fatalf("got container=%q explicit=%v, want %q explicit=true", flags.Container, flags.ContainerExplicit, tc.wantName)
			}
			if !reflect.DeepEqual(rest, tc.wantRest) {
				t.Fatalf("got rest=%v, want %v", rest, tc.wantRest)
			}
		})
	}
}

func TestParseHostFlagsContainerMissingValue(t *testing.T) {
	if _, _, err := ParseHostFlags([]string{"status", "--container"}, mapGetenv(nil)); err == nil {
		t.Fatalf("expected error for missing --container value")
	}
}

func TestParseHostFlagsContainerPrecedenceAndDefault(t *testing.T) {
	if DefaultContainerName != "auto-review" {
		t.Fatalf("DefaultContainerName = %q, want %q", DefaultContainerName, "auto-review")
	}
	if ContainerEnvVar != "AUTO_REVIEW_CONTAINER" {
		t.Fatalf("ContainerEnvVar = %q, want %q", ContainerEnvVar, "AUTO_REVIEW_CONTAINER")
	}
	if LocalEnvVar != "AUTO_REVIEW_LOCAL" {
		t.Fatalf("LocalEnvVar = %q, want %q", LocalEnvVar, "AUTO_REVIEW_LOCAL")
	}

	// Default when neither flag nor env var is set.
	flags, rest, err := ParseHostFlags([]string{"status"}, mapGetenv(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if flags.Container != DefaultContainerName || flags.ContainerExplicit {
		t.Fatalf("got container=%q explicit=%v, want %q explicit=false", flags.Container, flags.ContainerExplicit, DefaultContainerName)
	}
	if !reflect.DeepEqual(rest, []string{"status"}) {
		t.Fatalf("got rest=%v, want [status]", rest)
	}

	// Env var fallback.
	flags, _, err = ParseHostFlags([]string{"status"}, mapGetenv(map[string]string{
		ContainerEnvVar: "env-box",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if flags.Container != "env-box" || flags.ContainerExplicit {
		t.Fatalf("got container=%q explicit=%v, want env-box explicit=false", flags.Container, flags.ContainerExplicit)
	}

	// CLI flag overrides env var.
	flags, _, err = ParseHostFlags([]string{"--container=cli-box", "status"}, mapGetenv(map[string]string{
		ContainerEnvVar: "env-box",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if flags.Container != "cli-box" || !flags.ContainerExplicit {
		t.Fatalf("got container=%q explicit=%v, want cli-box explicit=true", flags.Container, flags.ContainerExplicit)
	}
}

func TestParseHostFlagsLocalAndEnvPrecedence(t *testing.T) {
	cases := []struct {
		name              string
		args              []string
		env               map[string]string
		wantLocal         bool
		wantLocalExplicit bool
		wantErr           bool
	}{
		{
			name:              "default proxy mode",
			args:              []string{"status"},
			wantLocal:         false,
			wantLocalExplicit: false,
		},
		{
			name:              "flag --local",
			args:              []string{"--local", "status"},
			wantLocal:         true,
			wantLocalExplicit: true,
		},
		{
			name:              "flag --local=true",
			args:              []string{"status", "--local=true"},
			wantLocal:         true,
			wantLocalExplicit: true,
		},
		{
			name:              "flag --local=false overrides env",
			args:              []string{"--local=false", "status"},
			env:               map[string]string{LocalEnvVar: "1"},
			wantLocal:         false,
			wantLocalExplicit: true,
		},
		{
			name:              "env 1 enables local",
			args:              []string{"status"},
			env:               map[string]string{LocalEnvVar: "1"},
			wantLocal:         true,
			wantLocalExplicit: false,
		},
		{
			name:              "env true enables local",
			args:              []string{"status"},
			env:               map[string]string{LocalEnvVar: "true"},
			wantLocal:         true,
			wantLocalExplicit: false,
		},
		{
			name:              "env 0 keeps proxy",
			args:              []string{"status"},
			env:               map[string]string{LocalEnvVar: "0"},
			wantLocal:         false,
			wantLocalExplicit: false,
		},
		{
			name:              "env false keeps proxy",
			args:              []string{"status"},
			env:               map[string]string{LocalEnvVar: "false"},
			wantLocal:         false,
			wantLocalExplicit: false,
		},
		{
			name:    "env invalid fails",
			args:    []string{"status"},
			env:     map[string]string{LocalEnvVar: "maybe"},
			wantErr: true,
		},
		{
			name:              "explicit --container overrides env local",
			args:              []string{"--container=prod-box", "status"},
			env:               map[string]string{LocalEnvVar: "1"},
			wantLocal:         false,
			wantLocalExplicit: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags, rest, err := ParseHostFlags(tc.args, mapGetenv(tc.env))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if flags.Local != tc.wantLocal || flags.LocalExplicit != tc.wantLocalExplicit {
				t.Fatalf("got local=%v explicit=%v, want local=%v explicit=%v", flags.Local, flags.LocalExplicit, tc.wantLocal, tc.wantLocalExplicit)
			}
			if !reflect.DeepEqual(rest, []string{"status"}) {
				t.Fatalf("got rest=%v, want [status]", rest)
			}
		})
	}
}

func TestParseHostFlagsLocalAndContainerMutualExclusion(t *testing.T) {
	cases := [][]string{
		{"--local", "--container", "box", "status"},
		{"--container=box", "--local=true", "status"},
		{"status", "--local", "--container=box"},
	}
	for _, args := range cases {
		if _, _, err := ParseHostFlags(args, mapGetenv(nil)); err == nil {
			t.Fatalf("expected mutual exclusion error for args=%v", args)
		}
	}
}

func TestParseHostFlagsDoubleDashTerminatorPreserved(t *testing.T) {
	args := []string{"--container=outer-box", "check", "--", "--container", "inner-box", "--local"}
	flags, rest, err := ParseHostFlags(args, mapGetenv(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if flags.Container != "outer-box" || !flags.ContainerExplicit || flags.Local {
		t.Fatalf("unexpected flags: %+v", flags)
	}
	wantRest := []string{"check", "--", "--container", "inner-box", "--local"}
	if !reflect.DeepEqual(rest, wantRest) {
		t.Fatalf("got rest=%v, want %v", rest, wantRest)
	}
}

func TestValidateContainerName(t *testing.T) {
	valid := []string{
		"auto-review",
		"a",
		"A1_b-2.3",
		"pr-reviewer.prod",
	}
	for _, name := range valid {
		if err := ValidateContainerName(name); err != nil {
			t.Fatalf("ValidateContainerName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"-leading-dash",
		"--exec",
		"has space",
		"slash/name",
		"semi;id",
		"$(id)",
		"`id`",
		"pipe|cmd",
		"amp&cmd",
		"line\nbreak",
	}
	for _, name := range invalid {
		if err := ValidateContainerName(name); err == nil {
			t.Fatalf("ValidateContainerName(%q) expected error, got nil", name)
		}
		if _, _, err := ParseHostFlags([]string{"--container", name, "status"}, mapGetenv(nil)); err == nil {
			t.Fatalf("ParseHostFlags with --container %q expected error, got nil", name)
		}
	}

	if _, _, err := ParseHostFlags([]string{"status"}, mapGetenv(map[string]string{
		ContainerEnvVar: "-bad-env",
	})); err == nil {
		t.Fatalf("ParseHostFlags with invalid %s expected error, got nil", ContainerEnvVar)
	}
}
