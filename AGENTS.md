# Agent Rules (hanzhad/pr-auto-review)

- **Workflow:** Work on a feature branch, open a pull request with context, and verify all CI checks pass before merging.
- **Three-Layer Contract:** Keep `README.md`, `--json` CLI contracts (`auto-review.sh`), and thin stdio MCP (`mcp/auto_review_mcp.py`) decoupled from SSH wrappers.
- **Approval Boundaries:** Keep `auto_review_status` and `auto_review_list` read-only (`allow`), keep `auto_review_setup` and `auto_review_toggle` gated (`ask`), and keep `token`, `claude-token`, `credential`, `login`, and `unlock-token` CLI-only.
- **Installer & Bundle:** Keep `plugin/` and `scripts/install.py` Python 3.11+ stdlib only, UTF-8 without BOM, and LF line endings.
- **Controlled Prose:** Write documentation, commit messages, and pull request descriptions in ASD-STE100 controlled technical prose.
- **Commits:** Use Conventional Commits (`feat:`, `fix:`, `chore:`, `docs:`, `test:`).
- **Public Safety:** Run `python3 scripts/scan.py --tree .` and `python3 scripts/scan.py --history` before pushing. Never commit tokens, credentials, personal emails, cross-repo references, issue numbers above 99, or personal home paths.
- **Verification:** Run `python3 -m unittest discover -s tests -v`, all five `tests/test-auto-review-*.sh` suites, `shellcheck`, and `python3 -m compileall -q scripts mcp tests`.
