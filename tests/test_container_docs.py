#!/usr/bin/env python3
"""Acceptance tests for v2 Dockerfile, docker-compose.yml, and docs alignment."""

from __future__ import annotations

import hashlib
import importlib.util
import re
import unittest
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parent.parent
DOCKERFILE_PATH = REPO_ROOT / "Dockerfile"
COMPOSE_PATH = REPO_ROOT / "docker-compose.yml"
README_PATH = REPO_ROOT / "README.md"
ARCH_DOC_PATH = REPO_ROOT / "docs" / "architecture.md"
OPS_DOC_PATH = REPO_ROOT / "docs" / "operations.md"
REQ_DOC_PATH = REPO_ROOT / "docs" / "v2-requirements.md"
SCAN_PATH = REPO_ROOT / "scripts" / "scan.py"

EXPECTED_REQUIREMENTS_SHA256 = (
    "ed78cf8e84dfb683e69d54593bd9b4bdcf7e3029162617cdda280f4d5d9213c0"
)
NAMED_VOLUMES = {
    "auto-review-state",
    "auto-review-clones",
    "auto-review-material",
}
EXPECTED_TMPFS_TARGETS = {
    "/run/auto-review",
    "/tmp",
    "/".join(("", "home", "reviewer")),
    "/".join(("", "home", "rv")),
}
STALE_V1_DOC_REFS = (
    "auto-review.sh",
    "entrypoint.sh",
    "unlock-token",
    "sync-tokens.sh",
    "bin/auto-review",
    "projects.json",
    "projects.example.json",
    "adapters/code",
    "adapters/task",
    "adapters/harness",
    "test-auto-review-",
    "auto_review_mcp.py",
    "auto_review_setup",
    "auto_review_toggle",
    "credential set",
    "credential list",
    "claude-token",
)


def _read_clean_text(path: Path) -> str:
    raw = path.read_bytes()
    if raw.startswith(b"\xef\xbb\xbf"):
        raise AssertionError(f"{path} must not contain a UTF-8 BOM")
    if b"\r" in raw:
        raise AssertionError(f"{path} must use LF line endings only")
    return raw.decode("utf-8", errors="strict")


def _load_scan_module() -> Any:
    spec = importlib.util.spec_from_file_location("scan", SCAN_PATH)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _strip_yaml_comment(line: str) -> str:
    in_single = False
    in_double = False
    for idx, ch in enumerate(line):
        if ch == "'" and not in_double:
            in_single = not in_single
        elif ch == '"' and not in_single:
            in_double = not in_double
        elif ch == "#" and not in_single and not in_double:
            if idx == 0 or line[idx - 1].isspace():
                return line[:idx]
    return line


def _unquote(value: str) -> str:
    value = value.strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
        return value[1:-1]
    return value


def _parse_flow_list(raw: str) -> list[str]:
    inner = raw.strip()[1:-1].strip()
    if not inner:
        return []
    return [_unquote(item) for item in inner.split(",") if item.strip()]


def _parse_compose(text: str) -> tuple[dict[str, dict[str, Any]], set[str]]:
    """Parse service fields and top-level volume names from docker-compose.yml."""
    services: dict[str, dict[str, Any]] = {}
    top_volumes: set[str] = set()
    section = ""
    current_service = ""
    current_key = ""
    current_indent = -1

    for raw_line in text.splitlines():
        cleaned = _strip_yaml_comment(raw_line).rstrip()
        if not cleaned.strip():
            continue
        indent = len(cleaned) - len(cleaned.lstrip(" "))
        stripped = cleaned.strip()

        if indent == 0 and stripped.endswith(":"):
            section = stripped[:-1].strip()
            current_service = ""
            current_key = ""
            current_indent = -1
            continue

        if section == "volumes" and indent == 2 and stripped.endswith(":"):
            top_volumes.add(_unquote(stripped[:-1]))
            continue

        if section != "services":
            continue

        if indent == 2 and stripped.endswith(":"):
            current_service = _unquote(stripped[:-1])
            services.setdefault(current_service, {})
            current_key = ""
            current_indent = -1
            continue

        if not current_service:
            continue

        if stripped.startswith("- ") and current_key and indent > current_indent:
            svc = services[current_service]
            existing = svc.setdefault(current_key, [])
            if isinstance(existing, list):
                existing.append(_unquote(stripped[2:]))
            continue

        if ":" in stripped and (current_indent == -1 or indent <= current_indent or indent == 4):
            key, val = stripped.split(":", 1)
            key = key.strip()
            val = val.strip()
            current_key = key
            current_indent = indent
            svc = services[current_service]
            if val.startswith("[") and val.endswith("]"):
                svc[key] = _parse_flow_list(val)
            elif val:
                svc[key] = _unquote(val)
            else:
                svc.setdefault(key, [])

    return services, top_volumes


class DockerfileTests(unittest.TestCase):
    def test_multistage_build_users_packages_and_entrypoint(self) -> None:
        self.assertTrue(DOCKERFILE_PATH.is_file(), "Dockerfile missing")
        text = _read_clean_text(DOCKERFILE_PATH)

        stages = re.findall(r"(?im)^FROM\s+([^\s]+)", text)
        self.assertGreaterEqual(len(stages), 2, f"expected multi-stage FROM, got {stages!r}")
        self.assertEqual(stages[0], "golang:1.24-bookworm")
        self.assertEqual(stages[-1], "ubuntu:24.04")

        runtime_idx = text.lower().find("from ubuntu:24.04")
        self.assertGreater(runtime_idx, 0)
        builder_stage = text[:runtime_idx]
        runtime_stage = text[runtime_idx:]

        self.assertIn("CGO_ENABLED=0", builder_stage)
        self.assertIn("go build", builder_stage)

        for pkg in (
            "tini",
            "ca-certificates",
            "git",
            "nodejs",
            "@anthropic-ai/claude-code",
            "agy",
        ):
            self.assertIn(pkg, runtime_stage, f"Dockerfile runtime stage missing {pkg!r}")

        self.assertRegex(runtime_stage, r"groupadd[^\n]*\b10001\b[^\n]*\breviewer\b")
        self.assertRegex(runtime_stage, r"useradd[^\n]*\b10001\b[^\n]*\breviewer\b")
        self.assertRegex(runtime_stage, r"groupadd[^\n]*\b10002\b[^\n]*\brv\b")
        self.assertRegex(runtime_stage, r"useradd[^\n]*\b10002\b[^\n]*\brv\b")

        self.assertRegex(
            runtime_stage,
            r'(?m)^ENTRYPOINT\s+\["/usr/bin/tini",\s*"-s",\s*"--",\s*"/usr/local/bin/auto-review"\]\s*$',
        )
        self.assertRegex(runtime_stage, r'(?m)^CMD\s+\["daemon"\]\s*$')

        self.assertNotIn("docker.sock", text)
        for obsolete in ("auto-review.sh", "entrypoint.sh", "projects.json", "lib/", "adapters/"):
            self.assertNotIn(obsolete, text, f"Dockerfile still references v1 artifact {obsolete!r}")


class DockerComposeTests(unittest.TestCase):
    def test_hardened_compose_isolation_and_volumes(self) -> None:
        self.assertTrue(COMPOSE_PATH.is_file(), "docker-compose.yml missing")
        text = _read_clean_text(COMPOSE_PATH)

        self.assertNotIn("docker.sock", text)
        for obsolete in ("projects.json", "AUTO_REVIEW_REGISTRY", "/etc/auto-review/legacy"):
            self.assertNotIn(obsolete, text, f"docker-compose.yml still references v1 {obsolete!r}")

        services, top_volumes = _parse_compose(text)
        self.assertTrue(services, "docker-compose.yml defines no services")
        self.assertEqual(top_volumes, NAMED_VOLUMES)

        svc = services.get("auto-review") or next(iter(services.values()))
        self.assertEqual(str(svc.get("init", "")).lower(), "true")
        self.assertEqual(str(svc.get("read_only", "")).lower(), "true")
        self.assertIn("no-new-privileges:true", svc.get("security_opt", []))
        self.assertIn("ALL", svc.get("cap_drop", []))
        cap_add = set(svc.get("cap_add", []))
        self.assertTrue({"SETUID", "SETGID"}.issubset(cap_add), f"unexpected cap_add: {cap_add!r}")

        volumes = svc.get("volumes", [])
        self.assertIsInstance(volumes, list)
        mounted_sources: set[str] = set()
        for mount in volumes:
            source = mount.split(":", 1)[0].strip()
            self.assertIn(
                source,
                NAMED_VOLUMES,
                f"disallowed or host bind mount in docker-compose.yml: {mount!r}",
            )
            mounted_sources.add(source)
        self.assertEqual(mounted_sources, NAMED_VOLUMES)

        tmpfs_targets = {entry.split(":", 1)[0].strip() for entry in svc.get("tmpfs", [])}
        self.assertTrue(
            EXPECTED_TMPFS_TARGETS.issubset(tmpfs_targets),
            f"missing expected tmpfs targets; got {tmpfs_targets!r}",
        )


class DocumentationAlignmentTests(unittest.TestCase):
    def test_v2_requirements_untouched(self) -> None:
        self.assertTrue(REQ_DOC_PATH.is_file(), "docs/v2-requirements.md missing")
        digest = hashlib.sha256(REQ_DOC_PATH.read_bytes()).hexdigest()
        self.assertEqual(digest, EXPECTED_REQUIREMENTS_SHA256)

    def test_docs_clean_and_aligned_with_v2(self) -> None:
        scan = _load_scan_module()
        for path in (README_PATH, ARCH_DOC_PATH, OPS_DOC_PATH):
            self.assertTrue(path.is_file(), f"missing documentation file: {path}")
            text = _read_clean_text(path)
            findings = scan.scan_tree(str(path), [])
            self.assertEqual(findings, [], f"scan findings in {path.name}: {findings}")
            for obsolete in STALE_V1_DOC_REFS:
                self.assertNotIn(
                    obsolete,
                    text,
                    f"{path.name} still references stale v1 item {obsolete!r}",
                )

        readme = _read_clean_text(README_PATH)
        for token in (
            "10001",
            "10002",
            "bwrap",
            "reviewer.sb",
            "config.yaml",
            "github-app",
            "github-pat",
            "github-issues",
            "linear",
            "claude-code",
            "agy",
        ):
            self.assertIn(token, readme, f"README.md missing v2 detail {token!r}")

        arch = _read_clean_text(ARCH_DOC_PATH)
        for token in (
            "10001",
            "10002",
            "bwrap",
            "reviewer.sb",
            "config.yaml",
            "Forge",
            "Tracker",
            "Harness",
            "secret set",
            "secret import",
            ".git",
        ):
            self.assertIn(token, arch, f"docs/architecture.md missing v2 detail {token!r}")
        self.assertTrue(
            "docker.sock" in arch or "docker socket" in arch.lower(),
            "docs/architecture.md must document docker.sock exclusion",
        )

        ops = _read_clean_text(OPS_DOC_PATH)
        for token in (
            "config.yaml",
            "secret set",
            "secret import",
            "repo add",
            "repo pause",
            "repo resume",
            "repo list",
            "daemon",
            "tick",
            "status",
            "health",
            "check",
            "probe",
            "mcp",
            "vps",
            "docker",
        ):
            self.assertIn(token, ops, f"docs/operations.md missing v2 detail {token!r}")


if __name__ == "__main__":
    unittest.main()
