#!/usr/bin/env python3
"""Stdio JSON-RPC 2.0 MCP server for pr-auto-review.

Exposes only non-secret repository management and status tools by delegating
to bin/auto-review (or AUTO_REVIEW_BIN). Uses Python 3 standard library only.
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Any, BinaryIO, Callable

sys.dont_write_bytecode = True

PROTOCOL_VERSION = "2024-11-05"
SERVER_INFO = {"name": "pr-auto-review", "version": "1.0.0"}

_REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\Z")
_MAX_REASON_LEN = 200
_STATUS_TIMEOUT_S = 30
_SETUP_TIMEOUT_S = 120


def resolve_auto_review_bin() -> str:
    """Resolve the auto-review CLI path from AUTO_REVIEW_BIN or repo bin/auto-review."""
    override = os.environ.get("AUTO_REVIEW_BIN", "").strip()
    if override:
        return override
    return str(Path(__file__).resolve().parent.parent / "bin" / "auto-review")


def validate_repo(raw: Any) -> str:
    """Validate an owner/repo slug against safe path and flag characters."""
    if not isinstance(raw, str) or not _REPO_RE.match(raw):
        raise ValueError("repo must match <owner>/<repo>")
    owner, name = raw.split("/", 1)
    for seg in (owner, name):
        if seg.startswith("-") or seg in (".", "..") or ".." in seg:
            raise ValueError("repo segments must not start with '-' or contain '..'")
    return raw


def validate_bool(raw: Any, label: str, default: bool = False) -> bool:
    """Validate an optional strict boolean parameter."""
    if raw is None:
        return default
    if not isinstance(raw, bool):
        raise ValueError(f"{label} must be a boolean")
    return raw


def validate_reason(raw: Any, action: str) -> str:
    """Validate optional pause reason (forbidden on resume, <= 200 chars, single-line)."""
    if raw is None:
        return ""
    if not isinstance(raw, str):
        raise ValueError("reason must be a string")
    if action == "resume" and raw != "":
        raise ValueError("reason is only valid when action is 'pause'")
    if len(raw) > _MAX_REASON_LEN:
        raise ValueError(f"reason must be <= {_MAX_REASON_LEN} characters")
    if "\r" in raw or "\n" in raw or "\x00" in raw:
        raise ValueError("reason must not contain CR, LF, or NUL bytes")
    return raw


def _check_allowed_keys(args: Any, allowed: frozenset[str], tool_name: str) -> dict[str, Any]:
    if args is None:
        args = {}
    if not isinstance(args, dict):
        raise ValueError(f"{tool_name} arguments must be a JSON object")
    unknown = sorted(set(args.keys()) - allowed)
    if unknown:
        raise ValueError(f"{tool_name} received unsupported argument(s): {', '.join(unknown)}")
    return args


def get_tools() -> list[dict[str, Any]]:
    """Return MCP tool definitions exposed by pr-auto-review."""
    return [
        {
            "name": "auto_review_status",
            "description": "Return daemon and active review status from auto-review status --json.",
            "inputSchema": {
                "type": "object",
                "properties": {},
                "additionalProperties": False,
            },
            "annotations": {"readOnlyHint": True},
        },
        {
            "name": "auto_review_list",
            "description": "List registered repositories and pause states from auto-review list --json.",
            "inputSchema": {
                "type": "object",
                "properties": {},
                "additionalProperties": False,
            },
            "annotations": {"readOnlyHint": True},
        },
        {
            "name": "auto_review_setup",
            "description": "Register, clone, and verify a repository in pr-auto-review.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "repo": {
                        "type": "string",
                        "description": "GitHub repository slug in owner/repo form.",
                    },
                    "all": {
                        "type": "boolean",
                        "description": "Review all open pull requests instead of only assigned ones.",
                    },
                    "self_review": {
                        "type": "boolean",
                        "description": "Also review pull requests authored by the token account.",
                    },
                },
                "required": ["repo"],
                "additionalProperties": False,
            },
            "annotations": {"readOnlyHint": False},
        },
        {
            "name": "auto_review_toggle",
            "description": "Pause or resume automated pull request reviews for a repository.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "repo": {
                        "type": "string",
                        "description": "GitHub repository slug in owner/repo form.",
                    },
                    "action": {
                        "type": "string",
                        "enum": ["pause", "resume"],
                        "description": "Whether to pause or resume automated reviews.",
                    },
                    "reason": {
                        "type": "string",
                        "description": "Optional single-line pause reason (valid only with action='pause').",
                    },
                },
                "required": ["repo", "action"],
                "additionalProperties": False,
            },
            "annotations": {"readOnlyHint": False},
        },
    ]


def _run_cli(argv: list[str], *, timeout: int) -> tuple[int, str, str]:
    bin_path = resolve_auto_review_bin()
    proc = subprocess.run(
        [bin_path, *argv],
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=timeout,
        check=False,
    )
    return proc.returncode, proc.stdout, proc.stderr


def _cli_failure(rc: int, stdout: str, stderr: str) -> tuple[bool, dict[str, Any]]:
    payload: dict[str, Any] = {
        "ok": False,
        "exit_code": rc,
        "stderr": stderr.strip(),
        "stdout": stdout.strip(),
    }
    try:
        parsed = json.loads(stdout)
        if isinstance(parsed, dict) and isinstance(parsed.get("error"), str):
            payload["error"] = parsed["error"]
    except ValueError:
        pass
    return False, payload


def call_tool(
    name: str,
    arguments: Any,
    runner: Callable[..., tuple[int, str, str]] = _run_cli,
) -> tuple[bool, dict[str, Any]]:
    """Validate tool inputs, run the corresponding CLI subcommand, and format the payload."""
    try:
        if name == "auto_review_status":
            _check_allowed_keys(arguments, frozenset(), name)
            rc, stdout, stderr = runner(["status", "--json"], timeout=_STATUS_TIMEOUT_S)
            if rc != 0:
                return _cli_failure(rc, stdout, stderr)
            try:
                data = json.loads(stdout)
                return True, {"ok": True, "status": data}
            except ValueError:
                return True, {"ok": True, "output": stdout.strip()}

        if name == "auto_review_list":
            _check_allowed_keys(arguments, frozenset(), name)
            rc, stdout, stderr = runner(["list", "--json"], timeout=_STATUS_TIMEOUT_S)
            if rc != 0:
                return _cli_failure(rc, stdout, stderr)
            try:
                data = json.loads(stdout)
                return True, {"ok": True, "registry": data}
            except ValueError:
                return True, {"ok": True, "output": stdout.strip()}

        if name == "auto_review_setup":
            args = _check_allowed_keys(arguments, frozenset({"repo", "all", "self_review"}), name)
            repo = validate_repo(args.get("repo"))
            review_all = validate_bool(args.get("all"), "all", default=False)
            self_review = validate_bool(args.get("self_review"), "self_review", default=False)
            argv = ["setup", repo]
            if review_all:
                argv.append("--all")
            if self_review:
                argv.append("--self-review")
            argv.append("--json")
            rc, stdout, stderr = runner(argv, timeout=_SETUP_TIMEOUT_S)
            if rc != 0:
                return _cli_failure(rc, stdout, stderr)
            try:
                data = json.loads(stdout)
                if isinstance(data, dict):
                    if data.get("ok") is False:
                        return _cli_failure(rc or 1, stdout, stderr)
                    return True, {
                        "ok": True,
                        "repo": data.get("repo", repo),
                        "all": data.get("all", review_all),
                        "self_review": data.get("self_review", self_review),
                        "paused": data.get("paused", False),
                        "result": data,
                    }
            except ValueError:
                pass
            return True, {
                "ok": True,
                "repo": repo,
                "all": review_all,
                "self_review": self_review,
                "output": stdout.strip(),
            }

        if name == "auto_review_toggle":
            args = _check_allowed_keys(arguments, frozenset({"repo", "action", "reason"}), name)
            repo = validate_repo(args.get("repo"))
            action = args.get("action")
            if action not in ("pause", "resume"):
                raise ValueError("action must be 'pause' or 'resume'")
            reason = validate_reason(args.get("reason"), action)
            argv = [action, repo]
            if action == "pause" and reason:
                argv.extend(["--reason", reason])
            argv.append("--json")
            rc, stdout, stderr = runner(argv, timeout=_STATUS_TIMEOUT_S)
            if rc != 0:
                return _cli_failure(rc, stdout, stderr)
            try:
                data = json.loads(stdout)
                if isinstance(data, dict):
                    if data.get("ok") is False:
                        return _cli_failure(rc or 1, stdout, stderr)
                    out_payload: dict[str, Any] = {
                        "ok": True,
                        "repo": data.get("repo", repo),
                        "action": action,
                        "paused": data.get("paused", action == "pause"),
                        "result": data,
                    }
                    if "reason" in data:
                        out_payload["reason"] = data["reason"]
                    return True, out_payload
            except ValueError:
                pass
            return True, {
                "ok": True,
                "repo": repo,
                "action": action,
                "output": stdout.strip(),
            }

        raise ValueError(f"unknown tool: {name}")
    except (ValueError, OSError, subprocess.TimeoutExpired) as exc:
        return False, {"ok": False, "error": str(exc)}


def read_frame(in_stream: BinaryIO) -> tuple[str, bytes] | None:
    """Read one JSON-RPC message using either NDJSON or Content-Length framing."""
    while True:
        line = in_stream.readline()
        if not line:
            return None
        stripped = line.strip()
        if not stripped:
            continue
        if stripped.startswith((b"{", b"[")):
            return "newline", stripped

        headers: dict[str, str] = {}
        while True:
            if b":" not in stripped:
                raise ValueError("invalid header line")
            key_b, val_b = stripped.split(b":", 1)
            headers[key_b.decode("ascii", errors="strict").strip().lower()] = (
                val_b.decode("ascii", errors="strict").strip()
            )
            next_line = in_stream.readline()
            if not next_line:
                raise EOFError("unexpected EOF in headers")
            stripped = next_line.strip()
            if not stripped:
                break

        raw_len = headers.get("content-length")
        if raw_len is None or not raw_len.isdigit():
            raise ValueError("missing or invalid Content-Length header")
        length = int(raw_len)
        body = in_stream.read(length)
        if len(body) != length:
            raise EOFError("unexpected EOF in body")
        return "content-length", body


def encode_frame(framing: str, payload: dict[str, Any]) -> bytes:
    """Encode a JSON-RPC response using the caller's framing style."""
    body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
    if framing == "newline":
        return body + b"\n"
    header = f"Content-Length: {len(body)}\r\n\r\n".encode("ascii")
    return header + body


def _jsonrpc_error(req_id: Any, code: int, message: str) -> dict[str, Any]:
    return {"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": message}}


def dispatch_message(
    msg: Any,
    *,
    runner: Callable[..., tuple[int, str, str]] = _run_cli,
) -> dict[str, Any] | None:
    """Dispatch one parsed JSON-RPC 2.0 request or notification."""
    if not isinstance(msg, dict):
        return _jsonrpc_error(None, -32600, "Invalid Request")
    req_id = msg.get("id")
    is_notification = "id" not in msg or req_id is None
    method = msg.get("method")
    if not isinstance(method, str):
        return None if is_notification else _jsonrpc_error(req_id, -32600, "Invalid Request")

    if method == "notifications/initialized" or method.startswith("notifications/"):
        return None
    if is_notification:
        return None

    params = msg.get("params")
    if params is None:
        params = {}

    if method == "initialize":
        result = {
            "protocolVersion": PROTOCOL_VERSION,
            "capabilities": {"tools": {}},
            "serverInfo": SERVER_INFO,
        }
        return {"jsonrpc": "2.0", "id": req_id, "result": result}

    if method == "ping":
        return {"jsonrpc": "2.0", "id": req_id, "result": {}}

    if method == "tools/list":
        return {"jsonrpc": "2.0", "id": req_id, "result": {"tools": get_tools()}}

    if method == "tools/call":
        if not isinstance(params, dict) or not isinstance(params.get("name"), str):
            return _jsonrpc_error(req_id, -32602, "Invalid params: expected tool name")
        tool_name = params["name"]
        if tool_name not in {t["name"] for t in get_tools()}:
            return _jsonrpc_error(req_id, -32602, f"Unknown tool: {tool_name}")
        ok, payload = call_tool(tool_name, params.get("arguments"), runner=runner)
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "content": [
                    {
                        "type": "text",
                        "text": json.dumps(payload, indent=2, sort_keys=True),
                    }
                ],
                "structuredContent": payload,
                "isError": not ok,
            },
        }

    return _jsonrpc_error(req_id, -32601, f"Method not found: {method}")


def serve_stdio(
    stdin: BinaryIO | None = None,
    stdout: BinaryIO | None = None,
    *,
    runner: Callable[..., tuple[int, str, str]] = _run_cli,
) -> int:
    """Run the JSON-RPC 2.0 stdio loop until EOF or broken pipe."""
    in_stream = stdin if stdin is not None else sys.stdin.buffer
    out_stream = stdout if stdout is not None else sys.stdout.buffer

    def _write(framing: str, resp: dict[str, Any]) -> bool:
        try:
            out_stream.write(encode_frame(framing, resp))
            out_stream.flush()
            return True
        except BrokenPipeError:
            return False

    while True:
        try:
            framed = read_frame(in_stream)
        except EOFError as exc:
            _write("content-length", _jsonrpc_error(None, -32700, f"Parse error: {exc}"))
            return 0
        except ValueError as exc:
            if not _write("newline", _jsonrpc_error(None, -32700, f"Parse error: {exc}")):
                return 0
            continue

        if framed is None:
            return 0

        framing, raw_body = framed
        try:
            msg = json.loads(raw_body.decode("utf-8"))
        except (ValueError, UnicodeDecodeError) as exc:
            if not _write(framing, _jsonrpc_error(None, -32700, f"Parse error: {exc}")):
                return 0
            continue

        resp = dispatch_message(msg, runner=runner)
        if resp is not None and not _write(framing, resp):
            return 0


if __name__ == "__main__":
    raise SystemExit(serve_stdio())
