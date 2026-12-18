package harness

import "context"

// ResolvedModel captures a validated harness model alias, backend ID, and optional effort.
type ResolvedModel struct {
	Alias  string
	ID     string
	Effort string
}

// Harness defines the staged AI review backend contract for M6a.
type Harness interface {
	Name() string
	Aliases() []string
	Models() []string
	DefaultModel() string
	ResolveModel(raw string) (ResolvedModel, error)
	Probe(ctx context.Context) error
}
