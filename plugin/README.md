# pr-auto-review Plugin

This plugin provides the `pr-auto-review` skill for inspecting and managing sandboxed pull request reviews through the `auto-review` CLI.

## Usage

Install the `auto-review` binary on your host or target container, then load the `./skills/pr-auto-review` skill.
Use `auto-review --help` and `auto-review <command> --help` to inspect available commands and flags.

## CLI-Only Security Boundaries

Run secret and daemon lifecycle commands only in an operator terminal:
`secret set`, `secret import`, `daemon`.
