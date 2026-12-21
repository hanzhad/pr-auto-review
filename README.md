# pr-auto-review

[![CI](https://github.com/hanzhad/pr-auto-review/actions/workflows/ci.yml/badge.svg)](https://github.com/hanzhad/pr-auto-review/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

`pr-auto-review` is a static Go binary that runs continuous pull request reviews inside a two-UID sandbox with RAM-only secrets.

## Why It Exists

Reviewing untrusted pull requests on a workstation exposes tokens, SSH keys, and shell access.
`pr-auto-review` separates gate control from code inspection across two privilege boundaries:

- **Privilege split (`10001` to `10002`):** The gate daemon (`uid 10001`) holds credentials in RAM or private `tmpfs`, clones repositories, and posts reviews. The review harness (`uid 10002`) inspects a `.git`-free read-only checkout inside Linux UID isolation, `bwrap`, or macOS `sandbox-exec` (`reviewer.sb`).
- **Commit-pinned reviews:** Each review records the target `head_sha` in the review body and GitHub metadata. New commits trigger a fresh review, while unchanged commits skip re-review.

## Architecture Overview

```mermaid
flowchart LR
  PR["Open GitHub PRs"] -->|Poll with ETag| Gate["Gate Daemon (uid 10001, RAM / tmpfs secrets)"]
  Gate -->|Stage .git-free checkout| Sandbox["Reviewer (uid 10002, bwrap / reviewer.sb)"]
  Sandbox -->|Structured verdict| Gate
  Gate -->|Post commit-pinned review| PR
```

`pr-auto-review` decouples orchestration across three Go adapter interfaces:

- **Forge:** `github` supports `github-app` (`[bot]` reviews and Check Runs) and `github-pat` (with `COMMENT` fallback on self-authored pull requests).
- **Tracker:** `github-issues` resolves linked GitHub issues, and `linear` resolves `TEAM-123` issues over GraphQL.
- **Harness:** `claude-code` and `agy` execute subscription CLI reviews without shell tools or direct API keys.

## Quick Start

**Warning:** Do not mount `/var/run/docker.sock` or host directories into the container.

1. Start the hardened container:

```sh
docker compose up -d
```

2. Create `config.yaml` inside `/var/lib/auto-review` (or `~/.config/auto-review/config.yaml` for host runs) with `auth`, `defaults`, and `repos`.
3. Deliver secrets over `stdin`:

```sh
printf '%s' "$GITHUB_PAT" | docker exec -i auto-review auto-review secret set gh_pat
printf '%s' "$CLAUDE_CODE_OAUTH_TOKEN" | docker exec -i auto-review auto-review secret set claude_oauth
```

4. Register a repository and inspect daemon health:

```sh
docker exec -i auto-review auto-review repo add owner/repo --json
docker exec -i auto-review auto-review health --json
docker exec -i auto-review auto-review status --json
```

## Example Review Output

```markdown
1. **[high]** `src/auth/session.go:42` — `verifyToken()` falls back to an empty secret when the key is unset.

---
_Automated review._ • Commit: a1b2c3d4
<!-- auto-review: {"v":1,"tool":"auto-review","sha":"a1b2c3d4","verdict":"findings","findings":1,"ts":1766000000} -->
```

When a pull request has no issues, `pr-auto-review` posts a clean review so downstream gates verify the exact `head_sha`.

## CLI Commands

Run `auto-review help` to list every subcommand. All operational commands accept `--json`:

- `auto-review daemon`: Run the continuous polling loop and `control.sock` server.
- `auto-review tick`: Run one scheduling pass or review a single pull request with `--pr`.
- `auto-review status`: Read active reviews, queue depth, and recent results.
- `auto-review health`: Verify runtime directory permissions, secret readiness, and adapter health.
- `auto-review check <owner/repo> <pr>`: Evaluate whether a pull request has a current review.
- `auto-review probe`: Verify embedded prompts, `reviewer.sb`, git operations, and sandbox isolation.
- `auto-review repo <add|pause|resume|list>`: Manage tracked repositories in `config.yaml`.
- `auto-review secret set <name>`: Store a single secret from `stdin`.
- `auto-review secret import`: Import multiple secrets from `stdin` (`auto`, `env`, or `json`).

## Platform Support

| Platform | Runtime Mode | Notes |
| --- | --- | --- |
| Linux / VPS | Docker daemon or `bwrap` | Runs headless with `--json` output |
| macOS | Docker or `sandbox-exec` | Uses `reviewer.sb` for native runs |
| Windows | Remote VPS via SSH | Runs `auto-review` commands on the remote host |

## Plugin Skill

The `plugin/` directory provides the `pr-auto-review` agent skill (`./skills/pr-auto-review`).
Agents discover commands and flags with `auto-review --help` and `auto-review <command> --help`, while `secret set`, `secret import`, and `daemon` stay CLI-only in an operator terminal.

## Documentation and Verification

- [Architecture Specification](docs/architecture.md) — Two-UID isolation, `bwrap`, `reviewer.sb`, adapters, and `config.yaml`.
- [Operations Runbook](docs/operations.md) — Container setup, `secret set`, `secret import`, `vps` mode, and troubleshooting.
- [v2 Architecture](docs/v2-architecture.md) and [v2 Requirements](docs/v2-requirements.md) — Detailed design and requirement matrix.
- [Security Policy](SECURITY.md) and [Contributing](CONTRIBUTING.md)

Run the verification suite before opening a pull request:

```sh
go vet ./...
go test -race ./...
python3 -m unittest discover -s tests -v
python3 -m compileall -q scripts tests
python3 scripts/scan.py --tree .
python3 scripts/scan.py --history
```
