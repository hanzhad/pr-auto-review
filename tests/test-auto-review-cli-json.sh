#!/usr/bin/env bash
# Black-box acceptance tests for uniform --json contracts and headless execution
# across list, setup, pause, resume, and status in auto-review.sh.
set -u
export AUTO_REVIEW_INSIDE_CONTAINER=1
here=$(cd "$(dirname "$0")/.." && pwd)

fail=0

check() { # $1 = label, $2 = want, $3 = got
  if [ "$2" = "$3" ]; then
    printf 'ok    %s\n' "$1"
  else
    printf 'FAIL  %s\n--- want\n%s\n--- got\n%s\n' "$1" "$2" "$3"
    fail=1
  fi
}

check_jq() { # $1 = label, $2 = json, $3 = jq filter
  if [ -n "$2" ] && printf '%s' "$2" | jq -e -s "length == 1 and (.[0] | ($3))" >/dev/null 2>&1; then
    printf 'ok    %s\n' "$1"
  else
    printf 'FAIL  %s\n--- filter: %s\n--- got\n%s\n' "$1" "$3" "$2"
    fail=1
  fi
}

lacks() { # $1 = label, $2 = text, $3 = forbidden substring
  case "$2" in
    *"$3"*)
      printf 'FAIL  %s\n--- must not contain: %s\n--- got\n%s\n' "$1" "$3" "$2"
      fail=1
      ;;
    *) printf 'ok    %s\n' "$1" ;;
  esac
}

fx=$(mktemp -d)
trap 'rm -rf "$fx"' EXIT

mkdir -p "$fx/bin" "$fx/tokens" "$fx/userhome/.local" "$fx/regdir" "$fx/clones"
ln -s "$fx/bin" "$fx/userhome/.local/bin"
chmod 700 "$fx/tokens"

reg="$fx/regdir/projects.json"
export HOME="$fx/userhome"
export AUTO_REVIEW_REGISTRY="$reg"
export AUTO_REVIEW_TOKEN_DIR="$fx/tokens"
export AUTO_REVIEW_LOCK_DIR="$fx/tokens"
export AUTO_REVIEW_CLONE_ROOT="$fx/clones"
export PATH="$fx/bin:$PATH"
unset DISPLAY WAYLAND_DISPLAY BROWSER

T_ACME="$(printf 'fixture-acme-token-%082d' 4)"
T_EXAMPLE="$(printf 'fixture-example-token-%079d' 7)"

cat >"$fx/bin/gh" <<'GH'
#!/usr/bin/env bash
case "${1:-} ${2:-}" in
  "repo clone")
    git init -q "$4" && git -C "$4" remote add origin "https://github.com/$3.git"
    exit $?
    ;;
  "pr list")
    echo '[]'
    exit 0
    ;;
  "api user")
    echo 'tester'
    exit 0
    ;;
esac
echo '{}'
exit 0
GH
chmod +x "$fx/bin/gh"

ar() {
  bash "$here/auto-review.sh" "$@" </dev/null
}

reset_state() {
  rm -rf "$fx/regdir" "$fx/clones"
  mkdir -p "$fx/regdir" "$fx/clones"
  rm -f "$fx/tokens"/*
  printf '%s\n' "$T_ACME" >"$fx/tokens/gh-acme.token"
  printf '%s\n' "$T_EXAMPLE" >"$fx/tokens/gh-example.token"
}

# 1. list --json on fresh registry
reset_state
out=$(ar list --json 2>"$fx/err.log"); rc=$?
check "list --json (empty): exit 0" 0 "$rc"
check_jq "list --json (empty): envelope and ok=true" "$out" \
  '.ok == true and .version == 1 and (.harness | type == "string" and length > 0) and (.model | type == "string" and length > 0) and (.projects | type == "object" and length == 0)'

# 2. setup --yes --json (defaults and flags)
out=$(ar setup acme/web --yes --json 2>"$fx/err.log"); rc=$?
check "setup acme/web --yes --json: exit 0" 0 "$rc"
check_jq "setup acme/web --yes --json: contract" "$out" \
  '.ok == true and .repo == "acme/web" and .all == false and .self_review == false and .paused == false'
lacks "setup --json: never leaks token" "$out" "$T_ACME"

out=$(ar setup example/api --all --self-review --yes --json 2>"$fx/err.log"); rc=$?
check "setup example/api --all --self-review --yes --json: exit 0" 0 "$rc"
check_jq "setup example/api --all --self-review --yes --json: contract" "$out" \
  '.ok == true and .repo == "example/api" and .all == true and .self_review == true and .paused == false'

out=$(ar setup acme/web --self-review --yes --json 2>"$fx/err.log"); rc=$?
check "setup re-run --self-review --yes --json: exit 0" 0 "$rc"
check_jq "setup re-run --self-review --yes --json: contract" "$out" \
  '.ok == true and .repo == "acme/web" and .all == false and .self_review == true and .paused == false'

# 3. pause --json and resume --json
out=$(ar pause acme/web --reason "maintenance window" --yes --json 2>"$fx/err.log"); rc=$?
check "pause --reason --yes --json: exit 0" 0 "$rc"
check_jq "pause --reason --yes --json: contract" "$out" \
  '.ok == true and .repo == "acme/web" and .paused == true and .reason == "maintenance window"'

out=$(ar pause example/api --json 2>"$fx/err.log"); rc=$?
check "pause without reason --json: exit 0" 0 "$rc"
check_jq "pause without reason --json: contract" "$out" \
  '.ok == true and .repo == "example/api" and .paused == true and (.reason == "" or .reason == null)'

# 4. list --json reflects registered and paused state
out=$(ar list --json 2>"$fx/err.log"); rc=$?
check "list --json (populated): exit 0" 0 "$rc"
check_jq "list --json (populated): reflects projects and pause states" "$out" \
  '.ok == true and .version == 1 and .projects["acme/web"].paused == true and .projects["acme/web"].paused_reason == "maintenance window" and .projects["acme/web"].self_review == true and .projects["example/api"].paused == true'

# 5. resume --yes --json
out=$(ar resume acme/web --yes --json 2>"$fx/err.log"); rc=$?
check "resume --yes --json: exit 0" 0 "$rc"
check_jq "resume --yes --json: contract" "$out" \
  '.ok == true and .repo == "acme/web" and .paused == false'

# 6. status --json stays valid alongside new commands
out=$(ar status --json 2>"$fx/err.log"); rc=$?
check "status --json: exit 0" 0 "$rc"
check_jq "status --json: contract" "$out" \
  '(.tokens | type == "array") and (.harnesses | type == "object")'

out=$(ar status --yes --json 2>"$fx/err.log"); rc=$?
check "status --yes --json: exit 0" 0 "$rc"
check_jq "status --yes --json: contract" "$out" \
  '(.tokens | type == "array") and (.harnesses | type == "object")'

out=$(ar status --json --unknown 2>"$fx/err.log"); rc=$?
check "status --json --unknown: non-zero" 1 "$([ "$rc" -ne 0 ] && echo 1 || echo 0)"
check_jq "status --json --unknown: ok=false and error" "$out" \
  '.ok == false and (.error | type == "string" and length > 0)'

# 7. --json failure envelopes (non-zero exit, ok=false, error message)
out=$(ar pause acme/missing --yes --json 2>"$fx/err.log"); rc=$?
check "pause unregistered --json: non-zero" 1 "$([ "$rc" -ne 0 ] && echo 1 || echo 0)"
check_jq "pause unregistered --json: ok=false and error" "$out" \
  '.ok == false and (.error | type == "string" and length > 0)'

out=$(ar resume acme/missing --yes --json 2>"$fx/err.log"); rc=$?
check "resume unregistered --json: non-zero" 1 "$([ "$rc" -ne 0 ] && echo 1 || echo 0)"
check_jq "resume unregistered --json: ok=false and error" "$out" \
  '.ok == false and (.error | type == "string" and length > 0)'

out=$(ar setup invalidrepo --yes --json 2>"$fx/err.log"); rc=$?
check "setup invalid repo --json: non-zero" 1 "$([ "$rc" -ne 0 ] && echo 1 || echo 0)"
check_jq "setup invalid repo --json: ok=false and error" "$out" \
  '.ok == false and (.error | type == "string" and length > 0)'

rm -f "$fx/tokens/gh-acme.token"
out=$(ar setup acme/missing-token --yes --json 2>"$fx/err.log"); rc=$?
check "setup missing token --json: non-zero" 1 "$([ "$rc" -ne 0 ] && echo 1 || echo 0)"
check_jq "setup missing token --json: ok=false and error" "$out" \
  '.ok == false and (.error | type == "string" and length > 0)'

exit "$fail"
