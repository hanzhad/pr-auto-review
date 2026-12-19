#!/usr/bin/env python3
"""Acceptance tests for the pr-auto-review plugin bundle and scripts/install.py."""

from __future__ import annotations

import ast
import importlib.util
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parent.parent
PLUGIN_DIR = REPO_ROOT / "plugin"
INSTALL_SCRIPT = REPO_ROOT / "scripts" / "install.py"
README_PATH = REPO_ROOT / "README.md"
SCAN_PATH = REPO_ROOT / "scripts" / "scan.py"

REQUIRED_PLUGIN_FILES = (
    "plugin.json",
    "README.md",
    "mcp_config.json",
    "skills/pr-auto-review/SKILL.md",
)

V2_MCP_TOOLS_ALLOW = (
    "auto_review_status",
    "auto_review_list",
    "auto_review_health",
    "auto_review_logs",
)
V2_MCP_TOOLS_ASK = (
    "auto_review_repo_add",
    "auto_review_repo_pause",
    "auto_review_repo_resume",
    "auto_review_tick",
)
V2_MCP_TOOLS = V2_MCP_TOOLS_ALLOW + V2_MCP_TOOLS_ASK
OBSOLETE_V1_MCP_REFS = (
    "auto_review_setup",
    "auto_review_toggle",
    "auto_review_mcp.py",
    "unlock-token",
)


def _load_scan_module() -> Any:
    spec = importlib.util.spec_from_file_location("scan", SCAN_PATH)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _read_clean_text(path: Path) -> str:
    raw = path.read_bytes()
    if raw.startswith(b"\xef\xbb\xbf"):
        raise AssertionError(f"{path} must not contain a UTF-8 BOM")
    if b"\r" in raw:
        raise AssertionError(f"{path} must use LF line endings only")
    return raw.decode("utf-8", errors="strict")


def _run_install(*args: str, home: Path | None = None) -> subprocess.CompletedProcess[str]:
    env = os.environ.copy()
    env["PYTHONDONTWRITEBYTECODE"] = "1"
    if home is not None:
        env["HOME"] = str(home)
        env["USERPROFILE"] = str(home)
    return subprocess.run(
        [sys.executable, "-B", str(INSTALL_SCRIPT), *args],
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )


def _server_entry(payload: dict[str, Any]) -> dict[str, Any]:
    servers = payload.get("mcpServers")
    assert isinstance(servers, dict), f"missing mcpServers in {payload!r}"
    entry = servers.get("pr-auto-review")
    assert isinstance(entry, dict), f"missing pr-auto-review entry in {servers!r}"
    return entry


class PluginBundleTests(unittest.TestCase):
    def test_plugin_files_exist_utf8_no_bom_lf_and_clean(self) -> None:
        self.assertTrue(PLUGIN_DIR.is_dir(), "plugin/ directory missing")
        for rel in REQUIRED_PLUGIN_FILES:
            path = PLUGIN_DIR / rel
            self.assertTrue(path.is_file(), f"missing plugin file: {rel}")
            text = _read_clean_text(path)
            self.assertTrue(text.strip(), f"empty plugin file: {rel}")

        scan = _load_scan_module()
        findings = scan.scan_tree(str(PLUGIN_DIR), [])
        self.assertEqual(findings, [], f"scan findings in plugin/: {findings}")

    def test_plugin_json_and_mcp_config_valid(self) -> None:
        plugin_meta = json.loads(_read_clean_text(PLUGIN_DIR / "plugin.json"))
        self.assertIsInstance(plugin_meta, dict)
        self.assertEqual(plugin_meta.get("name"), "pr-auto-review")
        self.assertIsInstance(plugin_meta.get("version"), str)
        self.assertTrue(plugin_meta.get("version"))
        self.assertIsInstance(plugin_meta.get("description"), str)
        self.assertTrue(plugin_meta.get("description"))
        self.assertEqual(plugin_meta.get("mcpServers"), "./mcp_config.json")
        self.assertIn("./skills/pr-auto-review", plugin_meta.get("skills", []))

        mcp_cfg = json.loads(_read_clean_text(PLUGIN_DIR / "mcp_config.json"))
        entry = _server_entry(mcp_cfg)
        self.assertEqual(entry.get("command"), "auto-review")
        self.assertEqual(entry.get("args"), ["mcp"])

    def test_skill_markdown_frontmatter_and_boundaries(self) -> None:
        skill_text = _read_clean_text(PLUGIN_DIR / "skills/pr-auto-review/SKILL.md")
        match = re.match(r"^---\n(.*?)\n---\n", skill_text, re.DOTALL)
        self.assertIsNotNone(match, "SKILL.md must start with YAML frontmatter")
        assert match is not None
        frontmatter = match.group(1)
        self.assertRegex(frontmatter, r"(?m)^name:\s*pr-auto-review\s*$")
        self.assertRegex(frontmatter, r"(?m)^description:\s*\S+")

        for label, doc_text in (
            ("SKILL.md", skill_text),
            ("plugin/README.md", _read_clean_text(PLUGIN_DIR / "README.md")),
        ):
            for tool in V2_MCP_TOOLS:
                self.assertIn(tool, doc_text, f"{label} missing v2 MCP tool {tool}")
            for boundary in ("allow", "ask", "secret set", "secret import"):
                self.assertIn(boundary, doc_text, f"{label} missing boundary {boundary!r}")
            self.assertIn("cli-only", doc_text.lower(), f"{label} missing cli-only section")
            for obsolete in OBSOLETE_V1_MCP_REFS:
                self.assertNotIn(obsolete, doc_text, f"{label} still references obsolete v1 symbol {obsolete!r}")


class InstallScriptTests(unittest.TestCase):
    def test_install_script_exists_and_uses_lf(self) -> None:
        self.assertTrue(INSTALL_SCRIPT.is_file(), "scripts/install.py missing")
        _read_clean_text(INSTALL_SCRIPT)

    def test_local_install_check_drift_and_preserves_config_json(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            target = Path(tmpdir) / "gemini"
            config_json = target / "config" / "config.json"
            config_json.parent.mkdir(parents=True, exist_ok=True)
            sentinel = '{"existing": true, "keep": "exact"}\n'
            config_json.write_text(sentinel, encoding="utf-8")

            proc = _run_install("local", "--target", str(target), "--json", home=Path(tmpdir))
            self.assertEqual(proc.returncode, 0, proc.stderr or proc.stdout)
            payload = json.loads(proc.stdout)
            self.assertTrue(payload.get("ok"))
            self.assertEqual(payload.get("mode"), "local")
            self.assertIsNone(payload.get("host"))
            self.assertEqual(payload.get("client"), "antigravity")
            self.assertIsInstance(payload.get("changed"), list)
            self.assertTrue(payload["changed"])
            self.assertIsInstance(payload.get("removed"), list)
            self.assertIsInstance(payload.get("snippets"), dict)

            install_root = target / "config" / "plugins" / "pr-auto-review"
            for rel in REQUIRED_PLUGIN_FILES:
                installed = install_root / rel
                self.assertTrue(installed.is_file(), f"missing installed file: {rel}")
                _read_clean_text(installed)

            installed_mcp = json.loads(_read_clean_text(install_root / "mcp_config.json"))
            entry = _server_entry(installed_mcp)
            self.assertEqual(entry.get("command"), "auto-review")
            self.assertEqual(entry.get("args"), ["mcp"])
            plugin_mcp = json.loads(_read_clean_text(PLUGIN_DIR / "mcp_config.json"))
            self.assertEqual(installed_mcp, plugin_mcp)

            self.assertEqual(config_json.read_text(encoding="utf-8"), sentinel)

            check_ok = _run_install(
                "local", "--target", str(target), "--check", "--json", home=Path(tmpdir)
            )
            self.assertEqual(check_ok.returncode, 0, check_ok.stderr or check_ok.stdout)
            check_data = json.loads(check_ok.stdout)
            self.assertTrue(check_data.get("ok"))
            self.assertEqual(check_data.get("changed"), [])

            drifted = install_root / "README.md"
            drifted.write_bytes(drifted.read_bytes().replace(b"\n", b"\r\n"))

            check_drift = _run_install(
                "local", "--target", str(target), "--check", "--json", home=Path(tmpdir)
            )
            self.assertEqual(check_drift.returncode, 1, check_drift.stdout)
            drift_data = json.loads(check_drift.stdout)
            self.assertTrue(drift_data.get("changed"))

            resync = _run_install("local", "--target", str(target), "--json", home=Path(tmpdir))
            self.assertEqual(resync.returncode, 0, resync.stderr or resync.stdout)
            _read_clean_text(drifted)

            check_clean = _run_install(
                "local", "--target", str(target), "--check", "--json", home=Path(tmpdir)
            )
            self.assertEqual(check_clean.returncode, 0, check_clean.stderr or check_clean.stdout)

            custom_bin = _run_install(
                "local", "--local-bin", "/opt/bin/auto-review", "--dry-run", "--json", home=Path(tmpdir)
            )
            self.assertEqual(custom_bin.returncode, 0, custom_bin.stderr or custom_bin.stdout)
            custom_entry = _server_entry(json.loads(custom_bin.stdout)["snippets"]["antigravity"])
            self.assertEqual(custom_entry, {"command": "/opt/bin/auto-review", "args": ["mcp"]})

    def test_ssh_install_renders_batchmode_ssh(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            target = Path(tmpdir) / "gemini"
            proc = _run_install(
                "--ssh",
                "dev-engine",
                "--remote-bin",
                "auto-review",
                "--target",
                str(target),
                "--json",
                home=Path(tmpdir),
            )
            self.assertEqual(proc.returncode, 0, proc.stderr or proc.stdout)
            payload = json.loads(proc.stdout)
            self.assertTrue(payload.get("ok"))
            self.assertEqual(payload.get("mode"), "ssh")
            self.assertEqual(payload.get("host"), "dev-engine")

            expected_args = ["-T", "-o", "BatchMode=yes", "dev-engine", "auto-review", "mcp"]
            installed_mcp = json.loads(
                _read_clean_text(target / "config" / "plugins" / "pr-auto-review" / "mcp_config.json")
            )
            entry = _server_entry(installed_mcp)
            self.assertEqual(entry.get("command"), "ssh")
            self.assertEqual(entry.get("args"), expected_args)

            snippet_entry = _server_entry(payload["snippets"]["antigravity"])
            self.assertEqual(snippet_entry.get("command"), "ssh")
            self.assertEqual(snippet_entry.get("args"), expected_args)

            check_ok = _run_install(
                "--ssh",
                "dev-engine",
                "--remote-bin",
                "auto-review",
                "--target",
                str(target),
                "--check",
                "--json",
                home=Path(tmpdir),
            )
            self.assertEqual(check_ok.returncode, 0, check_ok.stderr or check_ok.stdout)

            (target / "config" / "plugins" / "pr-auto-review" / "mcp_config.json").unlink()
            check_missing = _run_install(
                "--ssh",
                "dev-engine",
                "--remote-bin",
                "auto-review",
                "--target",
                str(target),
                "--check",
                "--json",
                home=Path(tmpdir),
            )
            self.assertEqual(check_missing.returncode, 1, check_missing.stdout)

    def test_client_claude_cursor_and_all_with_yes_headless(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            home = Path(tmpdir)
            target = home / "gemini"

            claude_proc = _run_install(
                "local",
                "--client",
                "claude",
                "--target",
                str(target),
                "--yes",
                "--json",
                home=home,
            )
            self.assertEqual(claude_proc.returncode, 0, claude_proc.stderr or claude_proc.stdout)
            claude_data = json.loads(claude_proc.stdout)
            self.assertTrue(claude_data.get("ok"))
            self.assertEqual(claude_data.get("client"), "claude")
            claude_entry = _server_entry(claude_data["snippets"]["claude"])
            self.assertIsInstance(claude_entry.get("command"), str)
            self.assertIsInstance(claude_entry.get("args"), list)

            cursor_proc = _run_install(
                "--ssh",
                "dev-engine",
                "--remote-bin",
                "auto-review",
                "--client",
                "cursor",
                "--target",
                str(target),
                "--yes",
                "--json",
                home=home,
            )
            self.assertEqual(cursor_proc.returncode, 0, cursor_proc.stderr or cursor_proc.stdout)
            cursor_data = json.loads(cursor_proc.stdout)
            self.assertTrue(cursor_data.get("ok"))
            self.assertEqual(cursor_data.get("client"), "cursor")
            cursor_entry = _server_entry(cursor_data["snippets"]["cursor"])
            self.assertEqual(cursor_entry.get("command"), "ssh")
            self.assertEqual(
                cursor_entry.get("args"),
                ["-T", "-o", "BatchMode=yes", "dev-engine", "auto-review", "mcp"],
            )

            all_proc = _run_install(
                "--ssh",
                "dev-engine",
                "--remote-bin",
                "auto-review",
                "--client",
                "all",
                "--target",
                str(target),
                "--yes",
                "--json",
                home=home,
            )
            self.assertEqual(all_proc.returncode, 0, all_proc.stderr or all_proc.stdout)
            all_data = json.loads(all_proc.stdout)
            self.assertTrue(all_data.get("ok"))
            for key in ("antigravity", "claude", "cursor"):
                self.assertIn(key, all_data.get("snippets", {}))

    def test_rejects_invalid_ssh_hostnames(self) -> None:
        self.assertTrue(INSTALL_SCRIPT.is_file(), "scripts/install.py missing")
        invalid_hosts = (
            "-evil",
            "--proxy",
            "-oProxyCommand=id",
            "host;id",
            "host$(whoami)",
            "bad host",
            "user@host:22",
            "../host",
            "host|cat",
            "",
        )
        with tempfile.TemporaryDirectory() as tmpdir:
            target = Path(tmpdir) / "gemini"
            for host in invalid_hosts:
                proc = _run_install(
                    f"--ssh={host}",
                    "--remote-bin",
                    "auto-review",
                    "--target",
                    str(target),
                    "--json",
                    home=Path(tmpdir),
                )
                self.assertNotEqual(proc.returncode, 0, f"expected failure for host {host!r}")
                self.assertFalse(
                    (target / "config" / "plugins" / "pr-auto-review").exists(),
                    f"unexpected install side effect for host {host!r}",
                )

    def test_preserves_unrelated_non_ascii_keys_in_claude_config(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            home = Path(tmpdir)
            preview = _run_install("local", "--client", "claude", "--dry-run", "--json", home=home)
            self.assertEqual(preview.returncode, 0, preview.stderr or preview.stdout)
            expected_entry = _server_entry(json.loads(preview.stdout)["snippets"]["claude"])

            claude_json = home / ".claude.json"
            payload = {
                "projects": {"/home/user/café": {"trusted": True}},
                "mcpServers": {"pr-auto-review": expected_entry},
            }
            original_bytes = (json.dumps(payload, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
            claude_json.write_bytes(original_bytes)

            check_proc = _run_install(
                "local", "--client", "claude", "--yes", "--check", "--json", home=home
            )
            self.assertEqual(check_proc.returncode, 0, check_proc.stderr or check_proc.stdout)
            check_data = json.loads(check_proc.stdout)
            self.assertTrue(check_data.get("ok"))
            self.assertEqual(check_data.get("changed"), [])

            apply_proc = _run_install("local", "--client", "claude", "--yes", "--json", home=home)
            self.assertEqual(apply_proc.returncode, 0, apply_proc.stderr or apply_proc.stdout)
            self.assertEqual(claude_json.read_bytes(), original_bytes)

    def test_install_script_stdlib_only_and_v2_contract(self) -> None:
        source = _read_clean_text(INSTALL_SCRIPT)
        for obsolete in OBSOLETE_V1_MCP_REFS + ("auto-review.sh", "projects.json"):
            self.assertNotIn(obsolete, source, f"install.py still references v1 symbol {obsolete!r}")

        tree = ast.parse(source, filename=str(INSTALL_SCRIPT))
        stdlib = sys.stdlib_module_names
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for alias in node.names:
                    self.assertIn(alias.name.split(".", 1)[0], stdlib)
            elif isinstance(node, ast.ImportFrom) and node.module:
                self.assertIn(node.module.split(".", 1)[0], stdlib)

        with tempfile.TemporaryDirectory() as tmpdir:
            proc = _run_install(
                "local",
                "--python-cmd",
                "python3",
                "--dry-run",
                "--json",
                home=Path(tmpdir),
            )
            self.assertEqual(proc.returncode, 0, proc.stderr or proc.stdout)
            entry = _server_entry(json.loads(proc.stdout)["snippets"]["antigravity"])
            self.assertEqual(entry, {"command": "auto-review", "args": ["mcp"]})


class ReadmeMatrixTests(unittest.TestCase):
    def test_readme_contains_platform_matrix_snippets_and_boundaries(self) -> None:
        readme = _read_clean_text(README_PATH)
        for platform in ("Linux / VPS", "macOS", "Windows"):
            self.assertIn(platform, readme)
        self.assertIn("scripts/install.py", readme)
        self.assertIn("--ssh", readme)
        for client in ("Antigravity", "Claude Code", "Cursor"):
            self.assertIn(client, readme)
        self.assertIn("allow", readme)
        self.assertIn("ask", readme)
        self.assertIn("cli-only", readme.lower())
        for tool in V2_MCP_TOOLS:
            self.assertIn(tool, readme, f"README.md missing v2 MCP tool {tool}")
        for cli_cmd in (
            "auto-review mcp",
            "daemon",
            "secret set",
            "secret import",
            "repo",
            "health",
            "check",
            "tick",
            "status",
            "probe",
        ):
            self.assertIn(cli_cmd, readme, f"README.md missing v2 CLI reference {cli_cmd!r}")
        for obsolete in OBSOLETE_V1_MCP_REFS + (
            "bin/auto-review",
            "auto-review.sh",
            "entrypoint.sh",
            "projects.json",
            "projects.example.json",
        ):
            self.assertNotIn(obsolete, readme, f"README.md still references v1 symbol {obsolete!r}")


if __name__ == "__main__":
    unittest.main()
