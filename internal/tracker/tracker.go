package tracker

import "context"

// TrackerRequest describes a pull request whose linked issues should be resolved.
type TrackerRequest struct {
	Repo    string
	PR      int
	Title   string
	Body    string
	HeadRef string
}

// IssueRef identifies a normalized issue reference and its relationship to a PR.
type IssueRef struct {
	Key  string
	Kind string // "closing" | "related"
}

// TaskBriefing holds rendered task context and resolution metadata for a PR.
type TaskBriefing struct {
	Markdown   string   `json:"markdown"`
	Fetched    int      `json:"fetched"`
	Unreadable []string `json:"unreadable,omitempty"`
	Additional []string `json:"additional,omitempty"`
}

// Tracker resolves linked task/issue context for pull requests.
type Tracker interface {
	Name() string
	ResolveIssues(ctx context.Context, req TrackerRequest) (TaskBriefing, error)
	Health(ctx context.Context) error
}
