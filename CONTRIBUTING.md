# Contributing

- Tests first: write a failing test, then make it pass.
- One behaviour per pull request, so each change can be reviewed and reverted cleanly.
- Run the full test suite and the public-safety scan before pushing:

  ```bash
  go vet ./...
  go test -race ./...
  go run ./cmd/repo-scan --tree .
  go run ./cmd/repo-scan --history
  ```

- If you keep a local deny list of private terms, pass `--deny-file` or set `SCAN_DENY_FILE`.
- Use a GitHub no-reply email address for commits.
