package factory

import (
	"fmt"
	"strings"

	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/harness/agy"
	"github.com/hanzhad/pr-auto-review/internal/harness/claudecode"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

// New constructs a Harness adapter for the configured profile kind or alias.
func New(profile model.AuthProfile, store secret.Store, binary string, runners ...sandbox.Runner) (harness.Harness, error) {
	switch strings.ToLower(strings.TrimSpace(profile.Kind)) {
	case "claude-code", "claude":
		profile.Kind = "claude-code"
		return claudecode.New(profile, store, binary, runners...)
	case "agy", "antigravity":
		profile.Kind = "agy"
		return agy.New(profile, store, binary, runners...)
	default:
		return nil, fmt.Errorf("harness: unsupported kind %q", profile.Kind)
	}
}
