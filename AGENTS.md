# Agent Rules (hanzhad/pr-auto-review)

- **Workflow:** Work on a feature branch, start each `v2` pull request with a `[test-writer] ` commit, and verify all CI checks before merging.
- **Go Architecture:** Place shared types in `internal/model/`, embedded assets in `assets.go`, the CLI entrypoint in `cmd/auto-review/`, and adapters or runtime packages under `internal/` (`config`, `secret`, `diff`, `prompt`, `gitops`, `sandbox`, `forge`, `tracker`, `harness`, `review`, `scheduler`, `daemon`, `cli`, `mcp`).
- **Approval Boundaries:** Expose eight MCP tools in `auto-review mcp`: four read-only (`allow`: `auto_review_status`, `auto_review_list`, `auto_review_health`, `auto_review_logs`) and four mutating (`ask`: `auto_review_repo_add`, `auto_review_repo_pause`, `auto_review_repo_resume`, `auto_review_tick`). Keep `secret set`, `secret import`, and credential operations CLI-only.
- **Installer & Bundle:** Keep `plugin/` and `scripts/install.py` Python 3.11+ stdlib only, UTF-8 without BOM, and LF line endings.
- **Controlled Prose:** Write documentation, commit messages, and pull request descriptions in ASD-STE100 controlled technical prose.
- **Commits:** Use Conventional Commits (`feat:`, `fix:`, `chore:`, `docs:`, `test:`).
- **Public Safety:** Run `python3 scripts/scan.py --tree .` and `python3 scripts/scan.py --history` before pushing. Never commit tokens, credentials, personal emails, cross-repo references, issue numbers above 99, or personal home paths.
- **Verification:** Run `go vet ./...`, `go test -race ./...`, `CGO_ENABLED=0` builds for `linux/amd64`, `linux/arm64`, and `darwin/arm64`, `python3 -m unittest discover -s tests -v`, and `python3 -m compileall -q scripts tests`.
