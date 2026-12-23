# Operations Runbook

This runbook covers container deployment, `config.yaml` setup, secret delivery, repository management, and troubleshooting for `pr-auto-review` v2.

## 1. Container Deployment (`docker`)

1. Build and start the container:

```sh
docker compose up -d
```

2. Verify the sandbox perimeter and embedded prompts with `probe`:

```sh
docker exec -i auto-review auto-review probe --json
```

3. Run operational CLI commands inside the running container:

```sh
docker exec -i auto-review auto-review status --json
```

Inside the container, `auto-review` automatically drops privileges from `uid 0` to `uid 10001` before executing commands or connecting to `control.sock`.

## 2. Writing `config.yaml`

`auto-review` resolves `config.yaml` from `--config <path>`, `AUTO_REVIEW_CONFIG`, `/var/lib/auto-review/config.yaml` (in container), or `$XDG_CONFIG_HOME/auto-review/config.yaml`.

**Warning:** Never store literal tokens or private keys inside `config.yaml`. Startup validation rejects files that contain literal secrets or unknown keys.

```yaml
version: 2
interval: 180s
concurrency: 2
secrets:
  mode: ram
auth:
  gh_app:
    kind: github-app
    app_id: 12345
    installation_id: 67890 # Optional; omit to auto-discover per owner via GET /app/installations
    private_key_secret: gh_app_key
  claude:
    kind: claude-code
    token_secret: claude_oauth
defaults:
  forge: github
  forge_auth: gh_app
  tracker: github-issues
  harness: claude-code
  harness_auth: claude
  model: sonnet
repos: []
```

`installation_id` is optional on `kind: github-app` profiles. When you omit `installation_id` (or set it to `0`), `auto-review` queries `GET /app/installations` per repository owner and caches discovered installation IDs and installation tokens in RAM until the key secret changes. Set a positive `installation_id` to pin one installation ID for that profile. Negative `installation_id` values fail configuration validation. When `installation_id` is omitted, `auto-review health` validates `GET /app` without requiring a pinned installation.

The daemon reloads `config.yaml` on every tick and keeps the previous valid configuration if a hand edit contains an error.

## 3. Delivering Secrets (`secret set` and `secret import`)

All secrets enter write-only over `stdin`. No command prints stored secret values.

```sh
# Store one secret (for example a GitHub App PEM key or PAT)
docker exec -i auto-review auto-review secret set gh_app_key < app-private-key.pem

# Store a Claude Code OAuth token
printf '%s' "$CLAUDE_CODE_OAUTH_TOKEN" | docker exec -i auto-review auto-review secret set claude_oauth

# Import multiple secrets from JSON or KEY=VALUE lines
docker exec -i auto-review auto-review secret import --format auto < secrets.env
```

When `daemon` runs, `secret set` and `secret import` push values over `control.sock` into daemon memory and mirror them to `tmpfs` (`/run/auto-review`).

### Opt-In Headless VPS Mode (`vps`)

For headless VPS deployments that supply secrets via environment variables or mounted files, set `secrets.mode: "vps"` in `config.yaml` or pass `--vps-secrets`:

```yaml
secrets:
  mode: vps
  vps:
    env:
      gh_pat: GITHUB_PAT
    files:
      gh_app_key: /run/secrets/github_app.pem
```

When `secrets.mode` is `"ram"` (default), `auto-review` ignores `secrets.vps` mappings completely.

## 4. Managing Repositories and Running Reviews

Use `repo` subcommands to update `config.yaml` atomically:

```sh
auto-review repo add owner/repo --json
auto-review repo add owner/repo --all --self-review --model opus --update --json
auto-review repo pause owner/repo --reason "maintenance" --json
auto-review repo resume owner/repo --json
auto-review repo list --json
```

Run manual inspections and scheduling passes:

```sh
auto-review daemon --json                # Continuous polling loop (NDJSON events)
auto-review tick --json                  # Run one bounded scheduling pass
auto-review tick owner/repo --pr 12 --dry-run --json
auto-review check owner/repo 12 --json   # Exit 0=reviewed, 2=unreviewed/stale, 3=findings
auto-review status --json                # Daemon phase, active reviews, recent results
auto-review health --json                # Secret readiness, forge, tracker, harness probes
auto-review probe --json                 # Prompt, git, and sandbox self-check
```

## 5. Logs and Troubleshooting

The daemon writes scrubbed JSON lines to `<runtime_dir>/daemon.log` (rotated at `2 MiB` with one backup file).

- **`401` or `404` latched harness fault:** `health` reports `faulted=true`. Rotate the token with `secret set` or `secret import`, or switch the configured model in `config.yaml`.
- **`probe` or `tick` fails with `CAP_SETUID` error inside Docker:** Ensure the container keeps `SETUID` and `SETGID` capabilities, or run `daemon` so CLI commands delegate over `control.sock`.
- **`security perimeter violation: /var/run/docker.sock exists`:** Remove the `docker.sock` mount from the container configuration immediately.
- **No PRs reviewed with `github-pat`:** By default `github-pat` reviews only PRs assigned to the token login. Enable `review_all: true` or pass `--all` to `repo add`.
- **Reviews remain skipped:** Verify CI status (`ci_gate: true` skips failed or pending CI) and confirm the PR does not carry the `no-review` label.

## 6. Ordered Fallback Routes

Define `routes` under `defaults` or a repository entry to configure ordered fallback across credentials, models, and harnesses.

```yaml
defaults:
  forge: github
  forge_auth: app
  tracker: github-issues
  routes:
    - harness: agy
      harness_auth: agy_primary
      model: sonnet
      effort: high
    - harness: agy
      harness_auth: agy_secondary
      model: flash
    - harness: claude-code
      harness_auth: cc_primary
      model: sonnet
```

- **Backward compatibility:** Existing `harness`, `harness_auth`, and `model` fields resolve as a single route. Do not mix `routes` with legacy fields in the same `defaults` or `repo` block.
- **Effort suffixes:** `effort` applies only to `agy` routes whose `model` does not contain `:`.
- **Scoped faults and cooldowns:** Authentication faults apply per `harness_auth` profile. Model faults apply per `(harness, model)`. Quota exhaustion applies a temporary cooldown per `(harness_auth, model)` (default `15m`).
- **Observability:** `status --json` reports `faults[].harness_auth` and active `cooldowns[]`. `health --json` reports `cooldown` and `cooldown_until` on harness entries.

## 7. Host CLI Proxy and Upgrades

When you run `auto-review` on a host machine, operational commands (`status`, `health`, `probe`, `tick`, `check`, `repo`, `secret`, `version`) proxy through `docker exec` into the target container.

- **Target container:** Pass `--container <name>` or set `AUTO_REVIEW_CONTAINER=<name>`. The default container name is `auto-review`.
- **Run locally:** Pass `--local` or set `AUTO_REVIEW_LOCAL=1` to run a proxied command on the host instead of inside the container. `daemon` always runs locally and rejects `--container`.
- **Flag terminator:** Use `--` before subcommand arguments that start with `--local` or `--container`.
- **Interactive stdin:** The proxy does not allocate a TTY (`-t`). It passes `-i` and forwards `stdin` only for `secret` commands.
- **Inside a container:** `auto-review` ignores `AUTO_REVIEW_CONTAINER`, strips `--local`, and rejects explicit `--container` and `upgrade`.

Use `auto-review upgrade` on the host to upgrade the container image and the host CLI binary together:

```sh
auto-review upgrade --check --json
auto-review upgrade --version v2.4.0 --drain-timeout 10m --json
auto-review upgrade --container-only --json
auto-review upgrade --cli-only --json
auto-review upgrade --force --json
```

- `--check` or `--dry-run` resolves the target release, inspects the container, and checks the host binary without making changes.
- `--version vX.Y.Z` selects an explicit release tag (required for downgrades).
- `--container-only` skips the host binary download and update.
- `--cli-only` skips container inspection, drain, cutover, and probe.
- `--force` reinstalls the target version even when the current version matches.
- `--drain-timeout <dur>` sets the maximum wait time for active reviews before cutover (default `10m`).
- `--json` emits a single JSON report containing `target_version`, `image_tag`, `container`, `cli`, `secrets_mode`, and `missing_secrets` names without secret values.

If the container upgrade fails or rolls back, `auto-review upgrade` stops before updating the host CLI binary so the two versions stay aligned.

### Secret Behavior After Upgrade

- **`ram` mode (default):** Stopping the container clears `/run/auto-review` (`tmpfs`). After cutover or rollback, `auto-review upgrade` reports missing secret names in `missing_secrets` (never values). Re-deliver each missing secret with `auto-review secret set <name>` or `auto-review secret import`.
- **`vps` mode:** When the container restarts, `auto-review` reads configured secrets from environment variables or mounted files automatically.
