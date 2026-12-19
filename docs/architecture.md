# Architecture and Sandbox Perimeter

`pr-auto-review` compiles to a single static Go binary (`CGO_ENABLED=0`) with embedded `prompt/*.md` templates and `reviewer.sb`.
The runtime isolates gate control from untrusted pull request code across two operating system users and three adapter interfaces.

## Two-UID Privilege Separation (`10001` vs `10002`)

The container entrypoint runs `tini` as `uid 0` so `auto-review` can drop privileges across all OS threads before spawning workers:

- **Gate (`uid 10001`, `reviewer`):** Keeps only `CAP_SETUID` and `CAP_SETGID`. It owns `/var/lib/auto-review`, `/run/auto-review`, repository clones, secret storage, and review submission.
- **Reviewer (`uid 10002`, `rv`):** Runs inside each harness invocation via Go `SysProcAttr.Credential` with zero Linux capabilities and an empty supplementary group list. It receives a clean `env -i` environment and an isolated temporary `HOME` directory.

On host machines outside Docker, `pr-auto-review` enforces isolation with `bwrap` on Linux and `sandbox-exec` with `reviewer.sb` on macOS.
The `bwrap` wrapper mounts `/` read-only, masks `runtime_dir` and personal credential directories (`~/.ssh`, `~/.aws`, `~/.config/gh`, `~/.gemini`, `~/.claude`), and binds only the scratch checkout and reviewer `HOME`.

## Container Perimeter and Filesystem Layout

The container startup check aborts immediately if `/var/run/docker.sock` exists (`docker.sock` access is forbidden).
`docker-compose.yml` enforces a read-only root filesystem, `no-new-privileges:true`, `cap_drop: [ALL]`, `cap_add: [SETUID, SETGID]`, and zero host bind mounts:

- `/var/lib/auto-review`: Persistent `config.yaml` state volume (`0700`, owned by `uid 10001`).
- `/var/lib/auto-review/clones`: Persistent bare/working clone volume (`0700`, owned by `uid 10001`).
- `/var/cache/auto-review-material`: Scratch checkout volume (`0755`, owned by `uid 10001`) so large diffs never exhaust a `128M` `tmpfs`.
- `/run/auto-review`, `/tmp`, `/home/reviewer`, `/home/rv`: Dedicated `tmpfs` mounts.

## Credential-Free Git and Scratch Checkouts

Git operations run as `uid 10001` with a scrubbed environment and a diskless `GIT_ASKPASS` helper over an inherited file descriptor pipe.
Before starting a reviewer subprocess, the worker copies the worktree into a unique directory under `AUTO_REVIEW_MATERIAL_ROOT`.
The copy step skips symlinks via `os.Lstat`, excludes `.git` completely, strips agent instruction files (`CLAUDE.md`, `AGENTS.md`, `GEMINI.md`, `.mcp.json`), and sets `0755`/`0644` permissions (`uid 10001`).
The worker deletes the scratch directory on exit.

## Write-Only Secret Store and Scrubber

Secrets enter only over `stdin` via `secret set` or `secret import` (up to `1 MiB`).
No `get` or `export` command exists.

- **RAM and `tmpfs` (default):** `daemon` holds secrets in `MemoryStore` and mirrors them to `TmpfsStore` when `TMPFS_MAGIC` is verified on Linux (`0700` directory, `0600` files).
- **Opt-in VPS mode:** Disabled by default (`secrets.mode: "ram"`). Enable `secrets.mode: "vps"` or `--vps-secrets` to read configured environment variables or mounted files.
- **Scrubber:** Redacts held secret values, dynamic PEM private key headers, URL credentials, and common token prefixes from logs and JSON errors.

## Three-Axis Adapter Architecture

1. **`Forge` (`internal/forge`):** Discovers open PRs with `ETag` (`If-None-Match`), inspects CI checks, lists reviews, and posts verdicts. The `github` adapter implements `github-app` (`[bot]` reviews, Check Runs) and `github-pat` (`COMMENT` fallback on self-PRs).
2. **`Tracker` (`internal/tracker`):** Resolves linked issue context from PR metadata (`github-issues` and `linear` GraphQL) without failing reviews on unreadable external issues.
3. **`Harness` (`internal/harness`):** Resolves models, executes `claude-code` or `agy` through `sandbox.Runner`, harvests refreshed `agy` OAuth tokens into `secret.Store`, parses verdicts, and latches `401`/`404` authentication faults until the model or secret changes.

## Configuration, Scheduler, and Control Socket

`config.yaml` uses strict YAML decoding (`KnownFields(true)`) and rejects literal tokens at startup.
The daemon reloads `config.yaml` on every tick, maintains a persistent round-robin repository cursor, tracks `CIPending` PRs across `304 Not Modified` responses, deduplicates reviews by `head_sha`, and serves authenticated local CLI and `auto-review mcp` requests over `<runtime_dir>/control.sock` (`SO_PEERCRED` / `LOCAL_PEERCRED`).
