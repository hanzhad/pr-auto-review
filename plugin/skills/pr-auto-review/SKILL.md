---
name: pr-auto-review
description: Inspect and manage sandboxed pull request reviews through the pr-auto-review MCP server.
---

# pr-auto-review

Use this skill to inspect daemon state and manage repositories through MCP.

## Available MCP Tools

### Read-Only (`allow`)

- `auto_review_status`: Read daemon phase, active reviews, and recent results.
- `auto_review_list`: List registered repositories and pause states.
- `auto_review_health`: Check runtime directory, secret readiness, and adapter health.
- `auto_review_logs`: Tail scrubbed daemon log lines (1 to 200).

### Mutating (`ask`)

- `auto_review_repo_add`: Register or update a repository in `config.yaml`.
- `auto_review_repo_pause`: Pause automated reviews for a repository.
- `auto_review_repo_resume`: Resume automated reviews for a paused repository.
- `auto_review_tick`: Trigger a review tick with optional bounded `wait`.

## CLI-Only Security Boundaries

Run secret and daemon lifecycle commands only in an operator terminal:

- `secret set`
- `secret import`
- `daemon`

## Workflow

1. Run `auto_review_status`, `auto_review_list`, and `auto_review_health` first.
2. Confirm with the owner before calling any `ask` tool (`auto_review_repo_add`, `auto_review_repo_pause`, `auto_review_repo_resume`, `auto_review_tick`).
3. Ask the operator to run `auto-review secret set` or `auto-review secret import` in a terminal if secrets are missing.
