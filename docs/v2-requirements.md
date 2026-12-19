# pr-auto-review v2 Requirements Specification

This specification defines the architecture, security model, configuration format, and acceptance criteria for `pr-auto-review` v2.0.

## 1. Distribution, Packaging, and Migration

### 1.1 Build Targets

- Compile `pr-auto-review` as a single static Go binary with no runtime interpreter dependencies.
- Publish release binaries for `linux/amd64`, `linux/arm64`, and `darwin/arm64`.
- Publish a hardened Linux container image to GitHub Container Registry (GHCR).
- Support native CLI execution on Linux and macOS.

### 1.2 Migration Scope

- Implement v2.0 as a clean break from v1 Bash scripts and `projects.json`.
- Do not include automatic migration converters for `projects.json`.
- Preserve the existing `prompt/*.md` review prompt templates and embed or load them without behavioral regression.

## 2. Three-Axis Adapter Architecture

Decouple review orchestration along three independent Go interfaces: `Forge`, `Tracker`, and `Harness`. Each adapter implements a narrow contract so new providers add zero core scheduler changes.

### 2.1 Forge Axis

The `Forge` interface handles pull request discovery, diff retrieval, commit status inspection, review submission, and check runs.

- **v2.0 GitHub adapter (`github`):**
  - **`github-app` (primary):** Authenticate as a GitHub App installation. Submit `[bot]` reviews with `APPROVE` or `REQUEST_CHANGES` verdicts. Publish an optional Check Run attached to `head_sha`.
  - **`github-pat` (fallback):** Authenticate with a personal access token. Fall back automatically to a `COMMENT` review when the token owner authored the pull request.
- **Extensibility:** Design the `Forge` interface for future GitLab, Forgejo, and Bitbucket adapters.

### 2.2 Tracker Axis

The `Tracker` interface resolves issue context linked from pull requests so reviewers verify requirement compliance.

- **v2.0 GitHub Issues adapter (`github-issues`):** Read linked GitHub issues referenced in the pull request description or branch metadata.
- **v2.0 Linear adapter (`linear`):** Query the Linear GraphQL API by issue keys matching the `TEAM-123` pattern. Verify request construction, parsing, and error handling with HTTP-mock unit tests.
- **Extensibility:** Design the `Tracker` interface for future Jira and Asana adapters.

### 2.3 Harness Axis

The `Harness` interface invokes the review agent against a prepared workspace and parses structured review verdicts.

- **v2.0 CLI harnesses (`agy`, `claude-code`):** Support subscription-based CLI harnesses without mandatory direct API keys.
- **Extensibility:** Design the `Harness` interface for future CLI or HTTP API review backends.

## 3. Security and Write-Only Secret Model

### 3.1 RAM-Only Write-Only Delivery (Default)

- Deliver secrets to the daemon through write-only CLI commands: `auto-review secret set <name>` for single entries and `auto-review secret import` for batch input over `stdin` from an external vault.
- Store secrets exclusively in daemon memory or in private container `tmpfs` (`0700`, owned by `uid 10001`).
- Do not implement `secret get`, `secret export`, or any command that prints secret values.
- Write zero secrets to the host filesystem.
- Ensure a machine reboot clears all in-memory secrets.
- Support automated re-push from an external vault after container updates without manual unlock steps.

### 3.2 Opt-In VPS Secret Mode

- Provide an explicit opt-in mode that reads secrets from environment variables or mounted files for headless VPS deployments.
- Disable this mode by default. Require an explicit configuration flag to enable it.

### 3.3 Container and Process Isolation

- Run the container with a read-only root filesystem.
- Do not mount `/var/run/docker.sock`.
- Do not bind-mount host directories into the container.
- Enforce two-UID privilege separation:
  - **`uid 10001` (gate):** Runs the daemon, holds forge and tracker credentials, manages scheduling, and posts review verdicts.
  - **`uid 10002` (reviewer):** Runs each harness subprocess via Go `SysProcAttr.Credential` with zero Linux capabilities and a scrubbed environment.
- Prepare a per-review read-only checkout on a dedicated scratch volume (not a `128M` `tmpfs`).
- Strip `.git` metadata from the checkout before launching the reviewer subprocess.
- Delete the per-review checkout directory when the worker exits.

## 4. Configuration and Scheduling

### 4.1 Declarative `config.yaml`

- Store all runtime settings in a single declarative `config.yaml` file.
- Validate the full configuration strictly at startup and reject unknown fields or broken references.
- Support named `auth` profiles, global defaults, and per-repository overrides (`forge_auth`, `tracker_auth`, `harness_auth`).
- Allow operators to edit `config.yaml` directly by hand or through CLI commands (`repo add`, `repo pause`, `repo resume`, `repo list`).

### 4.2 Polling Scheduler

- Poll configured repositories with HTTP `ETag` (`If-None-Match`) conditional requests to minimize API rate-limit consumption.
- Schedule repositories in fair round-robin order so one active repository cannot starve others.
- Bound concurrent reviews with a fixed worker pool and enforce per-review deadlines through `context.WithTimeout`.
- Isolate worker errors so a failed review or adapter error does not crash the daemon or block other repositories.
- Deduplicate reviews by `head_sha` so already-reviewed commits are skipped.
- Skip pull requests that fail the configured CI gate or carry the `no-review` label.
- Exclude webhooks from v2.0 scope.

## 5. CLI and Built-In Thin Stdio MCP

### 5.1 CLI Surface and `--json` Contract

Provide deterministic `--json` output on all operational subcommands:

- `auto-review daemon`: Run the continuous polling loop.
- `auto-review tick`: Execute one bounded scheduling pass and exit.
- `auto-review status`: Report daemon state, active workers, and repository summary.
- `auto-review health`: Report adapter reachability, secret readiness, and runtime health.
- `auto-review check`: Evaluate review verdict state for a target pull request.
- `auto-review repo add|pause|resume|list`: Manage tracked repositories in `config.yaml`.
- `auto-review secret set|import`: Deliver write-only secrets over `stdin`.

### 5.2 Built-In Stdio MCP (`auto-review mcp`)

Expose a thin stdio MCP server inside the same binary with strict approval boundaries:

- **Read-only (`allow`):** `status`, `list`, `health`, and `logs`.
- **Mutations (`ask`):** `repo add`, `repo pause`, `repo resume`, and `tick`.
- **CLI-only (never exposed via MCP):** All `secret` commands and credential delivery operations.

## 6. Acceptance Criteria for v2.0

1. **Packaging:** Static Go binaries build cleanly for `linux/amd64`, `linux/arm64`, and `darwin/arm64`, and the GHCR Linux image runs with a read-only rootfs and no host bind mounts.
2. **Prompts:** Existing `prompt/*.md` templates execute without regression in v2.0 reviews.
3. **Forge adapter:** `github-app` posts `[bot]` `APPROVE`/`REQUEST_CHANGES` reviews and optional Check Runs on `head_sha`; `github-pat` falls back automatically to `COMMENT` on self-authored pull requests.
4. **Tracker adapters:** `github-issues` and `linear` (`TEAM-123` GraphQL lookups) resolve issue context and pass HTTP-mock unit tests.
5. **Harness adapters:** `agy` and `claude-code` execute reviews using subscription CLI auth without requiring direct API keys.
6. **Secret isolation:** `secret set` and `secret import` load credentials into RAM or private `0700` `tmpfs` (`uid 10001`), write zero bytes to host storage, and expose no read/export command.
7. **Reviewer sandbox:** Reviewer subprocesses run as `uid 10002` via `SysProcAttr.Credential` with zero capabilities, scrubbed environment, and a `.git`-free read-only checkout on a scratch volume deleted on exit.
8. **Configuration and scheduling:** Strict `config.yaml` validation passes; CLI `repo` commands update `config.yaml` cleanly; polling honors `ETag`, round-robin fairness, bounded concurrency, `context.WithTimeout`, `head_sha` deduplication, CI-gate checks, and `no-review` skips.
9. **CLI and MCP contracts:** All CLI commands emit valid `--json` output; `auto-review mcp` exposes only the specified `allow` and `ask` tools and never exposes secret commands.
