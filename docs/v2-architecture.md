# pr-auto-review v2.0 Architecture

This document defines the Go component boundaries, interfaces, security perimeter, and requirement traceability for `pr-auto-review` v2.0.

## 1. System Overview and Constraints

`pr-auto-review` compiles to one static Go binary (`CGO_ENABLED=0`) for `linux/amd64`, `linux/arm64`, and `darwin/arm64`.
The release artifact runs on Linux and macOS hosts or inside a hardened Linux container on GHCR.
v2.0 removes legacy Bash scripts and `projects.json` without migration converters.
The binary embeds all `prompt/*.md` templates and `reviewer.sb` via `assets.go` so prompt behavior stays unchanged.

The runtime separates gate control (`uid 10001`) from untrusted code review (`uid 10002`).
The container mounts a read-only root filesystem, blocks `/var/run/docker.sock`, and uses no host bind mounts.
Secrets live in RAM or private `0700` `tmpfs` (`uid 10001`) by default.
Webhooks stay out of v2.0 scope.

## 2. Package Boundaries

Module `github.com/hanzhad/pr-auto-review` uses Go 1.24, the standard library, `go.yaml.in/yaml/v3`, and `golang.org/x/sys`.

| Package | Build Tags | Responsibility |
| --- | --- | --- |
| `assets.go` | All | Embed `prompt/*.md` as `PromptFS` and `reviewer.sb` as `SandboxProfile`. |
| `cmd/auto-review` | `linux`, `!linux` | Run askpass helper, verify no `docker.sock`, drop privileges, dispatch CLI commands. |
| `internal/model` | All | Define domain structs, `Config` structs, `StatusSnapshot`, and sentinel errors. |
| `internal/config` | All | Discover `config.yaml`, decode strict YAML, validate references, update repo entries atomically. |
| `internal/secret` | `linux`, `!linux` | Provide `Store`, `MemoryStore`, `TmpfsStore`, `VPSStore`, and `Scrubber`. |
| `internal/diff` | All | Strip generated files, classify paths, estimate read tokens, enforce diff scope. |
| `internal/prompt` | All | Render embedded `prompt/*.md` templates, parse machine marks, append review footers. |
| `internal/gitops` | All | Run credential-free clones, fetch `refs/pull/<pr>/head`, manage worktrees, compute diffs. |
| `internal/sandbox` | `linux`, `darwin`, `!linux && !darwin` | Stage `.git`-free scratch checkouts, spawn `uid 10002` workers, run `bwrap` or `sandbox-exec`. |
| `internal/forge` | All | Define `Forge` interface and `github` adapter (`github-app` and `github-pat`). |
| `internal/tracker` | All | Define `Tracker` interface, `githubissues` adapter, and `linear` GraphQL adapter. |
| `internal/harness` | All | Define `Harness` interface, `claudecode` and `agy` adapters, and fault latching. |
| `internal/review` | All | Orchestrate git prep, issue context, diff budget, sandbox execution, and review posting. |
| `internal/scheduler` | All | Poll with `ETag`, maintain round-robin order, run bounded workers, write `status.json`. |
| `internal/daemon` | `linux`, `darwin`, `!linux && !darwin` | Hold `daemon.lock`, reload config per tick, serve `control.sock`, rotate `daemon.log`. |
| `internal/cli` | All | Implement subcommands, delegate to `control.sock`, and emit deterministic `--json`. |
| `internal/mcp` | All | Serve stdio JSON-RPC 2.0 MCP tools with strict approval boundaries. |

## 3. Core Interfaces and Contracts

### 3.1 `Forge` (`internal/forge`)

The `Forge` interface abstracts pull request discovery, CI inspection, review retrieval, and verdict submission.
Future adapters for GitLab, Forgejo, or Bitbucket implement `Forge` without changes to `internal/scheduler` or `internal/review`.

- `Name() string`, `WhoAmI(ctx) (model.Identity, error)`, `GitToken(ctx) (string, error)`, and `Health(ctx, repo) error`.
- `GetPR(ctx, repo, pr)`, `ListOpenPRs(ctx, repo, opts, etag)`, `GetCIStatus(ctx, repo, headSHA)`, and `OnlyBaseMergesSince(ctx, repo, base, oldSHA, newSHA)`.
- `ListReviews(ctx, repo, pr)`, `ListReviewComments(ctx, repo, pr)`, `ListIssueComments(ctx, repo, pr)`, `SubmitReview(ctx, repo, pr, req)`, and `PublishCheckRun(ctx, repo, req)`.

The `github` adapter (`internal/forge/github`) supports two authentication modes:

- **`github-app`:** Sign RS256 JWTs from PKCS#1 or PKCS#8 keys in `secret.Store`. Resolve `[bot]` login via `GET /app`, cache installation tokens in RAM, submit `APPROVE` or `REQUEST_CHANGES`, and post optional Check Runs on `head_sha`.
- **`github-pat`:** Authenticate via `Bearer` token. Fall back to `COMMENT` when the token owner authored the pull request. Reject `publish_check_run: true` during config validation.

### 3.2 `Tracker` (`internal/tracker`)

The `Tracker` interface resolves linked issue context for a pull request without failing reviews on unreadable external issues.
Future Jira or Asana adapters implement the same contract.

- `Name() string`, `ResolveIssues(ctx, req) (TaskBriefing, error)`, and `Health(ctx) error`.
- **`github-issues`:** Parse closing and related keywords in PR bodies, scan branch names, query GraphQL `closingIssuesReferences`, and fetch up to 3 issues.
- **`linear`:** Match `TEAM-123` keys across title, body, and branch name, query Linear GraphQL, and verify behavior with `httptest.Server` mocks.

### 3.3 `Harness` (`internal/harness`)

The `Harness` interface abstracts model resolution, readiness probes, isolated execution, and verdict parsing.
CLI adapters inject `sandbox.Runner` so `internal/review` stays ready for future HTTP API backends.

- `Name() string`, `Aliases() []string`, `Models() []string`, `DefaultModel() string`, `ResolveModel(raw) (ResolvedModel, error)`, and `Probe(ctx) error`.
- `Execute(ctx, req) (ReviewOutput, error)`, `ParseVerdict(reviewText) model.Verdict`, and `ExtractError(stdout, stderr) string`.
- **`claude-code`:** Run `claude` with `--tools Read,Grep,Glob` and `--strict-mcp-config`, strip `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN`, and allow optional `CLAUDE_CODE_OAUTH_TOKEN`.
- **`agy`:** Run `agy` with `--disable-slash-commands`, seed read-only `settings.json`, harvest refreshed OAuth tokens into `secret.Store`, and reject `denied_actions`.
- Both harnesses return `model.ErrAuthFault` on `401` or `404` so the scheduler latches the fault until model or secret rotation.

### 3.4 `secret.Store` and `Scrubber` (`internal/secret`)

`secret.Store` enforces write-only credential handling across RAM, `tmpfs`, and opt-in VPS modes.

- `Set(ctx, name, value)`, `Import(ctx, items)`, `Status(ctx, names)`, `Scrubber() *Scrubber`, `Resolve(ctx, name)`, and `Generation(name) uint64`.
- Names match `^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`; `stdin` reads stop at `1 MiB`; CLI offers no `get` or `export` command.
- `MemoryStore` holds bytes in daemon RAM; `TmpfsStore` verifies `TMPFS_MAGIC` on Linux (`tmpfs_linux.go`) and writes `0600` files inside `0700` `runtime_dir/secrets`.
- `VPSStore` stays disabled unless `secrets.mode: "vps"` or `--vps-secrets` is set.
- `Scrubber` redacts held secret values, dynamic PEM key markers, URL userinfo, and known token prefixes across logs, errors, and JSON responses.

### 3.5 Sandbox, Git, and Privilege Separation (`cmd/auto-review`, `internal/gitops`, `internal/sandbox`)

Startup checks in `cmd/auto-review` abort if `/var/run/docker.sock` exists and drop container `uid 0` threads to `uid 10001` retaining only `CAP_SETUID` and `CAP_SETGID`.

- **`internal/gitops`:** Clone into `uid 10001` directories with a scrubbed environment and diskless `GIT_ASKPASS` via inherited FD 3 pipe. Fetch `refs/pull/<pr>/head` for forks.
- **`internal/sandbox`:** Copy the worktree to a scratch volume (`AUTO_REVIEW_MATERIAL_ROOT`), exclude `.git`, ignore symlinks via `os.Lstat`, strip agent instruction files, and set `0755`/`0644` permissions (`uid 10001`).
- Spawn each reviewer subprocess via `SysProcAttr.Credential` as `uid 10002` with zero capabilities, scrubbed `env -i`, and a dedicated `<HomeDir>` cleaned up on exit.
- Use `bwrap` on Linux hosts and embedded `reviewer.sb` via `sandbox-exec` on macOS hosts; delete the scratch checkout on worker exit.

### 3.6 Configuration and Scheduler (`internal/config`, `internal/scheduler`, `internal/daemon`)

- **`internal/config`:** Load `config.yaml` via `yaml.NewDecoder` with `KnownFields(true)`. Reject literal tokens, unknown fields, and broken `auth` references. Support hand edits and atomic `repo add|pause|resume|list` updates.
- **`internal/scheduler`:** Poll with `If-None-Match` (`ETag`), re-check `CIPending` PRs on `304 Not Modified`, advance a persistent round-robin cursor, bound concurrency, enforce `context.WithTimeout`, isolate worker errors, deduplicate by `head_sha`, enforce `ci_gate`, and skip `no-review` labels.
- **`internal/daemon`:** Hold `daemon.lock`, reload `config.yaml` per tick, serve `control.sock` (`SO_PEERCRED`/`LOCAL_PEERCRED`), hydrate `MemoryStore` from `TmpfsStore`, and rotate `daemon.log`.

### 3.7 CLI and Built-In Stdio MCP (`internal/cli`, `internal/mcp`)

Operational subcommands support deterministic `--json` output and delegate through `control.sock` when the daemon runs:
`daemon`, `tick`, `status`, `health`, `probe`, `check`, `repo add|pause|resume|list`, `secret set|import`, and `version`.

`auto-review mcp` runs a stdio JSON-RPC 2.0 server with strict approval boundaries:

- **`allow` (`readOnlyHint: true`):** `auto_review_status`, `auto_review_list`, `auto_review_health`, and `auto_review_logs`.
- **`ask` (`readOnlyHint: false`):** `auto_review_repo_add`, `auto_review_repo_pause`, `auto_review_repo_resume`, and `auto_review_tick`.
- **CLI-only:** Reject all `secret` or credential tool requests with JSON-RPC `-32602`.

## 4. Requirement Traceability Matrix

Every section in `docs/v2-requirements.md` maps to Go packages, container artifacts, and verification suites.

| Requirement | Summary | Packages and Artifacts | Verification |
| --- | --- | --- | --- |
| 1.1 Build Targets | Static Go binary (`linux/amd64`, `linux/arm64`, `darwin/arm64`), GHCR image, native CLI | `cmd/auto-review`, `Dockerfile`, `.github/workflows/release.yml` | Cross-compile CI matrix; `probe` tests |
| 1.2 Migration Scope | Clean break from Bash and `projects.json`; preserve `prompt/*.md` | `assets.go`, `internal/prompt`, `internal/config` | Golden prompt parity; legacy files removed |
| 2.1 Forge Axis | `Forge` contract; `github-app` `[bot]` + Check Run; `github-pat` self-PR fallback | `internal/forge`, `internal/forge/github` | `httptest.Server` JWT, PAT, Check Run tests |
| 2.2 Tracker Axis | `Tracker` contract; `github-issues` and `linear` (`TEAM-123` GraphQL) | `internal/tracker`, `internal/tracker/githubissues`, `internal/tracker/linear` | REST and GraphQL HTTP-mock unit tests |
| 2.3 Harness Axis | `Harness` contract; `claude-code` and `agy` subscription CLIs | `internal/harness`, `internal/harness/claudecode`, `internal/harness/agy` | Fixture envelope and CLI arg tests |
| 3.1 RAM-Only Secrets | Write-only `secret set` and `import`; RAM or `0700` `tmpfs`; no read/export | `internal/secret`, `internal/cli`, `internal/daemon` | `tmpfs`, socket, and zero-read tests |
| 3.2 Opt-In VPS Mode | Disabled by default; explicit config or `--vps-secrets` opt-in | `internal/config`, `internal/secret` | Default-deny and opt-in env/file tests |
| 3.3 Isolation | Read-only rootfs; no `docker.sock` or bind mounts; `10001`/`10002`; `.git`-free scratch | `cmd/auto-review`, `internal/sandbox`, `internal/gitops`, `Dockerfile`, `docker-compose.yml` | Linux capability and Docker isolation tests |
| 4.1 `config.yaml` | Single YAML; strict validation; `auth` profiles; defaults, overrides, `repo` CLI | `internal/config`, `internal/cli` | Unknown-field, broken-ref, atomic write tests |
| 4.2 Scheduler | `ETag`, round-robin, bounded pool, timeouts, error isolation, `head_sha`, CI, `no-review` | `internal/scheduler`, `internal/review`, `internal/diff` | Concurrent `ETag` 304, timeout, dedup tests |
| 5.1 CLI `--json` | Deterministic `--json` across `daemon`, `tick`, `status`, `health`, `check`, `repo`, `secret`, `probe` | `internal/cli`, `cmd/auto-review` | Subprocess CLI `--json` contract tests |
| 5.2 Stdio MCP | Built-in `auto-review mcp`; 4 `allow` tools, 4 `ask` tools, zero secret tools | `internal/mcp`, `plugin/`, `scripts/install.py` | JSON-RPC framing and boundary tests |
| 6.1–6.9 Criteria | End-to-end packaging, prompts, adapters, isolation, scheduling, CLI, and MCP gates | All packages above | `go test -race ./...`, `unittest`, `scan.py` |
