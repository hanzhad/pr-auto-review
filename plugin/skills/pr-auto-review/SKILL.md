---
name: pr-auto-review
description: Inspect and manage sandboxed pull request reviews through the pr-auto-review MCP server.
---

# pr-auto-review

Use this skill to inspect review status and manage registered repositories through MCP.

## Available MCP Tools

### Read-Only (`allow`)

- `auto_review_status`: Read daemon status, missing tokens, and active review counts.
- `auto_review_list`: List registered repositories and their pause states.

### Mutating (`ask`)

- `auto_review_setup`: Register and clone a repository (`repo`, optional `all`, `self_review`).
- `auto_review_toggle`: Pause or resume reviews for a repository (`repo`, `action`, optional `reason`).

## CLI-Only Security Boundaries

Never attempt to run secret or daemon-control actions through MCP. Run these commands only in an operator terminal:

- `token`
- `claude-token`
- `credential`
- `login`
- `unlock-token`
- `tick`, `set-global`, `up`, `down`

## Workflow

1. Run `auto_review_status` and `auto_review_list` to verify daemon health and repository state.
2. Confirm with the owner before calling `auto_review_setup` or `auto_review_toggle`.
3. Ask the operator to run `unlock-token`, `credential`, or `login` in a terminal if tokens or credentials are missing.
