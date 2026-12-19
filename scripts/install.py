#!/usr/bin/env python3
"""Cross-platform plugin and MCP installer for pr-auto-review."""

from __future__ import annotations

import argparse
import json
import os
import re
import stat
import sys
import tempfile
from pathlib import Path
from typing import Any

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parent.parent
PLUGIN_DIR = REPO_ROOT / "plugin"
SERVER_NAME = "pr-auto-review"

_HOST_RE = re.compile(r"^[A-Za-z0-9._-]+$")
_SKIP_NAMES = {"__pycache__", ".DS_Store"}


def validate_host(host: str) -> str:
    """Validate an SSH host alias against safe hostname characters."""
    if not host or host.startswith("-") or not _HOST_RE.fullmatch(host):
        raise ValueError(f"invalid ssh host: {host!r}")
    return host


def validate_bin(binary: str, flag_name: str) -> str:
    """Validate an auto-review executable name or path."""
    if (
        not binary
        or binary.startswith("-")
        or any(ch in binary for ch in ("\r", "\n", "\x00"))
    ):
        raise ValueError(f"invalid {flag_name}: {binary!r}")
    return binary


def validate_remote_bin(remote_bin: str) -> str:
    """Validate the remote auto-review executable name or path."""
    return validate_bin(remote_bin, "remote binary")


def normalize_text_bytes(raw: bytes) -> bytes:
    """Strip UTF-8 BOM and normalize line endings to LF."""
    if raw.startswith(b"\xef\xbb\xbf"):
        raw = raw[3:]
    return raw.replace(b"\r\n", b"\n").replace(b"\r", b"\n")


def build_server_entry(
    mode: str,
    *,
    host: str | None,
    remote_bin: str,
    local_bin: str,
) -> dict[str, Any]:
    """Render the MCP server command and args for local or SSH transport."""
    if mode == "ssh":
        assert host is not None
        return {
            "command": "ssh",
            "args": ["-T", "-o", "BatchMode=yes", host, remote_bin, "mcp"],
        }
    return {
        "command": local_bin,
        "args": ["mcp"],
    }


def _collect_plugin_files(mcp_payload: dict[str, Any]) -> dict[str, bytes]:
    if not PLUGIN_DIR.is_dir():
        raise FileNotFoundError(f"missing plugin directory: {PLUGIN_DIR}")
    files: dict[str, bytes] = {}
    mcp_bytes = (json.dumps(mcp_payload, indent=2) + "\n").encode("utf-8")
    for path in sorted(PLUGIN_DIR.rglob("*")):
        if not path.is_file():
            continue
        if any(part in _SKIP_NAMES for part in path.parts) or path.suffix in (".pyc", ".pyo"):
            continue
        rel = path.relative_to(PLUGIN_DIR).as_posix()
        if rel == "mcp_config.json":
            files[rel] = mcp_bytes
        else:
            files[rel] = normalize_text_bytes(path.read_bytes())
    files.setdefault("mcp_config.json", mcp_bytes)
    return files


def _atomic_write_bytes(dest: Path, content: bytes) -> None:
    """Write content atomically via a temporary file in dest's directory."""
    dest.parent.mkdir(parents=True, exist_ok=True)
    mode = stat.S_IMODE(dest.stat().st_mode) if dest.exists() else 0o644
    fd, tmp_name = tempfile.mkstemp(prefix=f".{dest.name}.tmp.", dir=str(dest.parent))
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(content)
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp_name, mode)
        os.replace(tmp_name, dest)
    except BaseException:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def _sync_antigravity(
    target: Path,
    mcp_payload: dict[str, Any],
    *,
    write: bool,
) -> tuple[list[str], list[str]]:
    install_root = target / "config" / "plugins" / SERVER_NAME
    desired = _collect_plugin_files(mcp_payload)
    changed: list[str] = []
    removed: list[str] = []

    for rel, content in desired.items():
        dest = install_root / rel
        existing = dest.read_bytes() if dest.is_file() else None
        if existing != content:
            changed.append(str(dest))
            if write:
                _atomic_write_bytes(dest, content)

    if install_root.is_dir():
        for existing_path in sorted(install_root.rglob("*")):
            if not existing_path.is_file():
                continue
            rel = existing_path.relative_to(install_root).as_posix()
            if rel not in desired:
                removed.append(str(existing_path))
                if write:
                    existing_path.unlink()
        if write:
            for dir_path in sorted(install_root.rglob("*"), reverse=True):
                if dir_path.is_dir():
                    try:
                        dir_path.rmdir()
                    except OSError:
                        pass

    return changed, removed


def _plan_mcp_json_merge(
    config_path: Path,
    entry: dict[str, Any],
    *,
    write: bool,
) -> list[str]:
    data: dict[str, Any] = {}
    if config_path.is_file():
        existing_raw = config_path.read_bytes()
        text = normalize_text_bytes(existing_raw).decode("utf-8", errors="strict")
        if text.strip():
            loaded = json.loads(text)
            if not isinstance(loaded, dict):
                raise ValueError(f"expected JSON object in {config_path}")
            data = loaded

    servers = data.get("mcpServers")
    if servers is None:
        servers = {}
        data["mcpServers"] = servers
    elif not isinstance(servers, dict):
        raise ValueError(f"expected mcpServers object in {config_path}")

    if servers.get(SERVER_NAME) == entry:
        return []

    servers[SERVER_NAME] = entry
    desired = (json.dumps(data, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
    if write:
        _atomic_write_bytes(config_path, desired)
    return [str(config_path)]


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Install pr-auto-review plugin and MCP configuration."
    )
    parser.add_argument(
        "mode",
        nargs="?",
        help="Optional mode ('local'). Omit when using --ssh.",
    )
    parser.add_argument(
        "--ssh",
        dest="ssh_host",
        metavar="HOST",
        default=None,
        help="Configure remote MCP over ssh -T -o BatchMode=yes HOST.",
    )
    parser.add_argument(
        "--remote-bin",
        default="auto-review",
        help="Remote executable name or path for --ssh mode (default: auto-review).",
    )
    parser.add_argument(
        "--local-bin",
        default="auto-review",
        help="Local executable name or path for local MCP mode (default: auto-review).",
    )
    parser.add_argument(
        "--client",
        choices=("antigravity", "claude", "cursor", "all"),
        default="antigravity",
        help="Target MCP client (default: antigravity).",
    )
    parser.add_argument(
        "--target",
        default=None,
        help="Antigravity config root directory (default: ~/.gemini).",
    )
    parser.add_argument(
        "--python-cmd",
        default=None,
        help="Deprecated no-op compatibility flag retained from v1.",
    )
    parser.add_argument(
        "--check",
        action="store_true",
        help="Exit 0 when installed files match expected state, 1 on drift.",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Report planned changes without writing files.",
    )
    parser.add_argument(
        "--yes",
        action="store_true",
        help="Accept non-interactive updates for headless automation.",
    )
    parser.add_argument(
        "--write-mcp",
        action="store_true",
        help="Write ~/.claude.json when --client claude or all is selected.",
    )
    parser.add_argument(
        "--json",
        action="store_true",
        help="Emit machine-readable JSON output.",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", newline="\n")
    parser = _build_parser()
    args = parser.parse_args(argv)
    want_json = bool(args.json)

    try:
        if args.mode is not None and args.mode != "local":
            raise ValueError(f"unsupported positional mode: {args.mode!r}")
        if args.mode == "local" and args.ssh_host is not None:
            raise ValueError("cannot specify both 'local' and '--ssh'")

        mode = "ssh" if args.ssh_host is not None else "local"
        host = validate_host(args.ssh_host) if mode == "ssh" else None
        remote_bin = validate_remote_bin(args.remote_bin)
        local_bin = validate_bin(args.local_bin.strip(), "local binary")

        entry = build_server_entry(
            mode,
            host=host,
            remote_bin=remote_bin,
            local_bin=local_bin,
        )
        mcp_payload = {"mcpServers": {SERVER_NAME: entry}}

        clients = (
            ("antigravity", "claude", "cursor")
            if args.client == "all"
            else (args.client,)
        )
        snippets = {client: mcp_payload for client in clients}

        write = not (args.check or args.dry_run)
        changed: list[str] = []
        removed: list[str] = []

        if "antigravity" in clients:
            target = Path(args.target).expanduser() if args.target else (Path.home() / ".gemini")
            ag_changed, ag_removed = _sync_antigravity(target, mcp_payload, write=write)
            changed.extend(ag_changed)
            removed.extend(ag_removed)

        if "claude" in clients and (args.write_mcp or args.yes):
            claude_path = Path.home() / ".claude.json"
            changed.extend(_plan_mcp_json_merge(claude_path, entry, write=write))

        if "cursor" in clients:
            cursor_path = Path.home() / ".cursor" / "mcp.json"
            changed.extend(_plan_mcp_json_merge(cursor_path, entry, write=write))

        ok = (not changed and not removed) if args.check else True
        result = {
            "ok": ok,
            "mode": mode,
            "host": host,
            "client": args.client,
            "changed": changed,
            "removed": removed,
            "snippets": snippets,
        }

        if want_json:
            sys.stdout.write(json.dumps(result, indent=2) + "\n")
        else:
            status_word = "up-to-date" if not changed and not removed else "changed"
            sys.stdout.write(
                f"pr-auto-review ({mode}, client={args.client}): {status_word} "
                f"(changed={len(changed)}, removed={len(removed)})\n"
            )
            if "claude" in clients and not (args.write_mcp or args.yes):
                sys.stdout.write(
                    "Claude Code snippet (~/.claude.json):\n"
                    + json.dumps(mcp_payload, indent=2)
                    + "\n"
                )
        return 1 if (args.check and (changed or removed)) else 0
    except (ValueError, OSError, json.JSONDecodeError) as exc:
        if want_json:
            sys.stdout.write(json.dumps({"ok": False, "error": str(exc)}) + "\n")
        else:
            sys.stderr.write(f"error: {exc}\n")
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
