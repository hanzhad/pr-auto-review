# pr-auto-review Plugin

This plugin connects coding agents to the `auto-review mcp` stdio server.

## Installation

Install locally for Antigravity:

```bash
python3 scripts/install.py local
```

Install over SSH for a remote host:

```bash
python3 scripts/install.py --ssh <host>
```

Pass `--client claude`, `--client cursor`, or `--client all` to target other MCP clients.

## MCP Tools

- `allow` (read-only): `auto_review_status`, `auto_review_list`, `auto_review_health`, `auto_review_logs`
- `ask` (state-changing): `auto_review_repo_add`, `auto_review_repo_pause`, `auto_review_repo_resume`, `auto_review_tick`

## CLI-Only Security Boundaries

Secret and daemon lifecycle commands remain CLI-only:
`secret set`, `secret import`, `daemon`, `token`, `claude-token`, `credential`, `login`.
