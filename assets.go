package assets

import "embed"

// PromptFS embeds the versioned review prompt templates.
//
//go:embed prompt/*.md
var PromptFS embed.FS

// SandboxProfile embeds the macOS sandbox-exec profile.
//
//go:embed reviewer.sb
var SandboxProfile []byte
