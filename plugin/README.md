# pr-auto-review Plugin

This plugin connects coding agents to the `pr-auto-review` stdio MCP server.

## Installation

Install locally for Antigravity:

```bash
python3 scripts/install.py local
```

Install over SSH for a remote host:

```bash
python3 scripts/install.py --ssh <host>
```

Use `--client claude`, `--client cursor`, or `--client all` to target other MCP clients.

## MCP Tools

- `allow` (read-only): `auto_review_status`, `auto_review_list`
- `ask` (state-changing): `auto_review_setup`, `auto_review_toggle`

## Security Boundaries

Credential, token, and daemon lifecycle commands remain CLI-only:
`token`, `claude-token`, `credential`, `login`, `unlock-token`, `tick`, `set-global`, `up`, `down`.
