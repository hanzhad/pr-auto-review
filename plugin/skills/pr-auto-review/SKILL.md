---
name: pr-auto-review
description: Inspect and manage sandboxed pull request reviews through the auto-review CLI.
---

# pr-auto-review

## Purpose

`pr-auto-review` runs automated pull request reviews inside a two-UID sandbox with RAM-only secrets.

## When to Use

Use this skill when you need to inspect review status, check pull request review state, verify runtime health, manage tracked repositories, or trigger a review pass with the `auto-review` CLI.

## CLI Self-Discovery

Discover available commands and flags directly from the installed binary instead of relying on hardcoded command lists:

- Run `auto-review --help` to list top-level commands and global flags.
- Run `auto-review <command> --help` to inspect subcommands, arguments, and options.

## Credential and Safety Boundaries

- Keep `secret set`, `secret import`, and `daemon` lifecycle commands in an operator terminal.
- Never print, log, or request stored secret values.
- Confirm with the owner before running state-changing repository or review commands.
