package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrAuthFault       = errors.New("harness authentication fault")
	ErrQuotaExhausted  = errors.New("harness quota exhausted")
	ErrModelInvalid    = errors.New("harness model invalid")
	ErrRateLimited     = errors.New("api rate limit exceeded")
	ErrSecretNotFound  = errors.New("secret not found")
	ErrConfigInvalid   = errors.New("configuration invalid")
	ErrPerimeterFailed = errors.New("sandbox perimeter check failed")
)

type QuotaExhaustedError struct {
	RetryAfter time.Duration
	Message    string
}

func (e QuotaExhaustedError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", ErrQuotaExhausted, e.Message)
	}
	return ErrQuotaExhausted.Error()
}

func (e QuotaExhaustedError) Unwrap() error { return ErrQuotaExhausted }

type VerdictKind string

const (
	VerdictClean            VerdictKind = "clean"
	VerdictFindings         VerdictKind = "findings"
	VerdictSkippedLowRisk   VerdictKind = "skipped_low_risk"
	VerdictSkippedGenerated VerdictKind = "skipped_generated"
	VerdictMalformed        VerdictKind = "malformed"
)

type Verdict struct {
	Kind        VerdictKind `json:"kind"`
	Findings    int         `json:"findings"`
	NonBlocking bool        `json:"non_blocking,omitempty"`
	Summary     string      `json:"summary"`
}

type PullRequest struct {
	Number      int
	Title       string
	Body        string
	Author      string
	AuthorIsBot bool
	IsDraft     bool
	HeadSHA     string
	HeadRef     string
	BaseRef     string
	UpdatedAt   time.Time
	Labels      []string
	Assignees   []string
}

type Review struct {
	ID          int64
	Author      string
	CommitID    string
	State       string
	Body        string
	SubmittedAt time.Time
}

type Comment struct {
	ID                int64
	Author            string
	Path              string
	Line              int
	InReplyToID       int64
	AuthorAssociation string
	Body              string
	CreatedAt         time.Time
}

type InlineComment struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Side      string `json:"side,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`
	Body      string `json:"body"`
}

type CIState string

const (
	CISettled CIState = "settled"
	CIPending CIState = "pending"
	CIFailed  CIState = "failed"
	CIUnknown CIState = "unknown"
)

type CIStatus struct {
	State      CIState
	Items      []CICheckItem
	Unreadable []string
}

type CICheckItem struct {
	Name       string
	Status     string
	Conclusion string
	Kind       string
	AppSlug    string
}

type Identity struct {
	Login   string `json:"login"`
	AppSlug string `json:"app_slug,omitempty"`
	IsApp   bool   `json:"is_app"`
}

type RateLimitInfo struct {
	CoreRemaining    int   `json:"core_remaining"`
	CoreLimit        int   `json:"core_limit"`
	CoreResetAt      int64 `json:"core_reset_at"`
	GraphQLRemaining int   `json:"graphql_remaining"`
	GraphQLLimit     int   `json:"graphql_limit"`
	GraphQLResetAt   int64 `json:"graphql_reset_at"`
	Throttled        bool  `json:"throttled"`
}

type ActiveReview struct {
	Repo      string `json:"repo"`
	PR        int    `json:"pr"`
	SHA       string `json:"sha"`
	Model     string `json:"model"`
	Lines     int    `json:"lines"`
	StartedAt string `json:"started_at"`
	TimeoutS  int    `json:"timeout_s"`
}

type QueuedPR struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
}

type RecentResult struct {
	SHA        string `json:"sha"`
	Result     string `json:"result"`
	ErrorKind  string `json:"error_kind,omitempty"`
	HTTPStatus *int   `json:"http_status"`
	Reason     string `json:"reason,omitempty"`
	Retryable  bool   `json:"retryable"`
	Attempts   int    `json:"attempts"`
	At         string `json:"at"`
}

type TickError struct {
	ErrorKind string `json:"error_kind"`
	Reason    string `json:"reason"`
	At        string `json:"at"`
}

type HarnessFault struct {
	Kind        string `json:"kind"`
	Harness     string `json:"harness"`
	HarnessAuth string `json:"harness_auth,omitempty"`
	Model       string `json:"model"`
	Reason      string `json:"reason"`
	LatchedAt   string `json:"latched_at"`
}

type StatusSnapshot struct {
	Phase         string                  `json:"phase"`
	Active        []ActiveReview          `json:"active"`
	Queued        []QueuedPR              `json:"queued"`
	IntervalS     int                     `json:"interval_s"`
	StartedAt     string                  `json:"started_at,omitempty"`
	LastTickAt    string                  `json:"last_tick_at,omitempty"`
	LastRepo      string                  `json:"last_repo,omitempty"`
	LastPR        int                     `json:"last_pr,omitempty"`
	Result        string                  `json:"result,omitempty"`
	FinishedAt    string                  `json:"finished_at,omitempty"`
	RateLimit     *RateLimitInfo          `json:"rate_limit,omitempty"`
	TickErrors    map[string]TickError    `json:"tick_errors,omitempty"`
	RecentResults map[string]RecentResult `json:"recent_results,omitempty"`
	Faults        []HarnessFault          `json:"faults,omitempty"`
	Cooldowns     []RouteCooldown         `json:"cooldowns,omitempty"`
}

type RouteCooldown struct {
	Harness     string `json:"harness"`
	HarnessAuth string `json:"harness_auth,omitempty"`
	Model       string `json:"model"`
	Reason      string `json:"reason"`
	Until       string `json:"until"`
}

type RouteConfig struct {
	Harness     string `yaml:"harness"`
	HarnessAuth string `yaml:"harness_auth,omitempty"`
	Model       string `yaml:"model"`
	Effort      string `yaml:"effort,omitempty"`
}

func (r RouteConfig) EffectiveModel() string {
	if r.Effort != "" && r.Model != "" && !strings.Contains(r.Model, ":") {
		return r.Model + ":" + r.Effort
	}
	return r.Model
}

type Config struct {
	Version        int                    `yaml:"version"`
	Interval       string                 `yaml:"interval"`
	Concurrency    int                    `yaml:"concurrency"`
	SlotsPerTick   int                    `yaml:"slots_per_tick"`
	MemoryFloorMB  int                    `yaml:"memory_floor_mb"`
	ReviewMemoryMB int                    `yaml:"review_memory_mb"`
	Secrets        SecretsConfig          `yaml:"secrets"`
	Auth           map[string]AuthProfile `yaml:"auth"`
	Defaults       DefaultsConfig         `yaml:"defaults"`
	Repos          []RepoConfig           `yaml:"repos"`
}

type SecretsConfig struct {
	Mode       string    `yaml:"mode"`
	RuntimeDir string    `yaml:"runtime_dir"`
	VPS        VPSConfig `yaml:"vps"`
}

type VPSConfig struct {
	Env   map[string]string `yaml:"env"`
	Files map[string]string `yaml:"files"`
}

type AuthProfile struct {
	Kind             string `yaml:"kind"`
	AppID            int64  `yaml:"app_id"`
	InstallationID   int64  `yaml:"installation_id,omitempty"`
	PrivateKeySecret string `yaml:"private_key_secret"`
	TokenSecret      string `yaml:"token_secret"`
	BaseURL          string `yaml:"base_url"`
	Endpoint         string `yaml:"endpoint"`
	OAuth            bool   `yaml:"oauth"`
	CommentOnly      bool   `yaml:"comment_only"`
}

type DefaultsConfig struct {
	Forge           string   `yaml:"forge"`
	ForgeAuth       string   `yaml:"forge_auth"`
	Tracker         string   `yaml:"tracker"`
	TrackerAuth     string   `yaml:"tracker_auth"`
	Harness         string   `yaml:"harness"`
	HarnessAuth     string   `yaml:"harness_auth"`
	Model           string   `yaml:"model"`
	SmallModel      string   `yaml:"small_model"`
	SmallUnder      int      `yaml:"small_under"`
	ReviewAll       bool     `yaml:"review_all"`
	SelfReview      bool     `yaml:"self_review"`
	SkipBots        bool     `yaml:"skip_bots"`
	SkipBranches    []string `yaml:"skip_branches"`
	SkipLabels      []string `yaml:"skip_labels"`
	SkipIfOnly      []string `yaml:"skip_if_only"`
	PlanOver        int      `yaml:"plan_over"`
	PlanOverFiles   int      `yaml:"plan_over_files"`
	ReadBudget      int      `yaml:"read_budget"`
	Timeout         string   `yaml:"timeout"`
	CIGate          *bool    `yaml:"ci_gate"`
	PublishCheckRun bool     `yaml:"publish_check_run"`
	CheckRunName    string   `yaml:"check_run_name"`

	Routes []RouteConfig `yaml:"routes,omitempty"`
}

type RepoConfig struct {
	Repo            string   `yaml:"repo"`
	Paused          bool     `yaml:"paused"`
	PausedReason    string   `yaml:"paused_reason"`
	Forge           string   `yaml:"forge"`
	ForgeAuth       string   `yaml:"forge_auth"`
	Tracker         string   `yaml:"tracker"`
	TrackerAuth     string   `yaml:"tracker_auth"`
	Harness         string   `yaml:"harness"`
	HarnessAuth     string   `yaml:"harness_auth"`
	Model           string   `yaml:"model"`
	SmallModel      string   `yaml:"small_model"`
	SmallUnder      *int     `yaml:"small_under"`
	ReviewAll       *bool    `yaml:"review_all"`
	SelfReview      *bool    `yaml:"self_review"`
	SkipBots        *bool    `yaml:"skip_bots"`
	SkipBranches    []string `yaml:"skip_branches"`
	SkipLabels      []string `yaml:"skip_labels"`
	SkipIfOnly      []string `yaml:"skip_if_only"`
	CIGate          *bool    `yaml:"ci_gate"`
	PublishCheckRun *bool    `yaml:"publish_check_run"`

	Routes []RouteConfig `yaml:"routes,omitempty"`
}
