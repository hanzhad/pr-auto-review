#!/usr/bin/env python3
"""Acceptance tests for GitHub Actions CI and release workflows."""

from __future__ import annotations

import re
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
WORKFLOWS_DIR = REPO_ROOT / ".github" / "workflows"
CI_WORKFLOW = WORKFLOWS_DIR / "ci.yml"
RELEASE_WORKFLOW = WORKFLOWS_DIR / "release.yml"

USES_RE = re.compile(r"^\s*(?:-\s*)?uses:\s*['\"]?([^'\"\s#]+)['\"]?")
PINNED_SHA_RE = re.compile(r"^[^@]+@[0-9a-f]{40}$")
EXPECTED_TMPFS_TARGETS = (
    "/run/auto-review",
    "/tmp",
    "/".join(("", "home", "reviewer")),
    "/".join(("", "home", "rv")),
)


def _read_clean_text(path: Path) -> str:
    raw = path.read_bytes()
    if raw.startswith(b"\xef\xbb\xbf"):
        raise AssertionError(f"{path} must not contain a UTF-8 BOM")
    if b"\r" in raw:
        raise AssertionError(f"{path} must use LF line endings only")
    return raw.decode("utf-8", errors="strict")


class WorkflowPinningAndSafetyTests(unittest.TestCase):
    def test_all_workflows_pinned_to_40_char_sha(self) -> None:
        self.assertTrue(CI_WORKFLOW.is_file(), ".github/workflows/ci.yml missing")
        self.assertTrue(RELEASE_WORKFLOW.is_file(), ".github/workflows/release.yml missing")

        workflow_files = sorted(
            list(WORKFLOWS_DIR.glob("*.yml")) + list(WORKFLOWS_DIR.glob("*.yaml"))
        )
        self.assertTrue(workflow_files, "no workflow files found")

        for wf in workflow_files:
            text = _read_clean_text(wf)
            uses_refs: list[str] = []
            for lineno, line in enumerate(text.splitlines(), 1):
                match = USES_RE.match(line)
                if not match:
                    continue
                ref = match.group(1)
                uses_refs.append(ref)
                self.assertRegex(
                    ref,
                    PINNED_SHA_RE,
                    f"{wf.name}:{lineno}: unpinned action reference {ref!r}",
                )
            self.assertTrue(uses_refs, f"{wf.name} must contain at least one uses: reference")


class CIWorkflowTests(unittest.TestCase):
    def test_ci_keeps_core_jobs_and_adds_docker_isolation(self) -> None:
        self.assertTrue(CI_WORKFLOW.is_file(), ".github/workflows/ci.yml missing")
        text = _read_clean_text(CI_WORKFLOW)
        jobs = _extract_jobs(text)

        for required in ("go", "python", "scan", "docker-isolation"):
            self.assertIn(required, jobs, f"ci.yml missing job {required!r}")

        docker_job = jobs["docker-isolation"]
        self.assertRegex(docker_job, r"\bdocker\s+build\b")
        self.assertRegex(docker_job, r"\bdocker\s+run\b")
        self.assertIn("--read-only", docker_job)
        self.assertRegex(docker_job, r"--cap-drop(?:=|\s+)ALL\b")
        self.assertRegex(docker_job, r"--cap-add(?:=|\s+)SETUID\b")
        self.assertRegex(docker_job, r"--cap-add(?:=|\s+)SETGID\b")
        self.assertRegex(
            docker_job,
            r"--security-opt(?:=|\s+)no-new-privileges(?::true)?\b",
        )
        for target in EXPECTED_TMPFS_TARGETS:
            self.assertRegex(
                docker_job,
                rf"--tmpfs(?:=|\s+){re.escape(target)}(?:[:\s\"']|$)",
                f"docker-isolation missing tmpfs mount for {target}",
            )
        self.assertRegex(docker_job, r"\bprobe\b")
        self.assertIn("docker.sock", docker_job)
        self.assertNotRegex(
            docker_job,
            r"(?:-v|--volume|--mount)[^\n]*/var/run/docker\.sock",
        )

    def test_ci_go_runs_smoke_suite_and_docker_gates_with_privdrop(self) -> None:
        text = _read_clean_text(CI_WORKFLOW)
        jobs = _extract_jobs(text)

        go_job = jobs["go"]
        self.assertRegex(go_job, r"\bgo\s+vet\s+\./\.\.\.")
        self.assertRegex(go_job, r"\bgo\s+test\s+-race\s+\./\.\.\.")
        self.assertIn("CGO_ENABLED=0", go_job)
        for token in ("linux", "darwin", "amd64", "arm64", "./cmd/auto-review"):
            self.assertIn(token, go_job, f"go job missing cross-build token {token!r}")
        self.assertRegex(
            go_job,
            r"AUTO_REVIEW_SMOKE_BIN=[^\n]*auto-review-linux-amd64[^\n]*\bgo\s+test\s+-race\s+\./cmd/auto-review\b",
        )

        docker_job = jobs["docker-isolation"]
        self.assertIn("git merge-base", docker_job)
        self.assertIn("git diff --name-only", docker_job)
        self.assertIn("github.event_name", docker_job)
        self.assertIn('run="true"', docker_job)
        self.assertIn("docs/.*", docker_job)
        self.assertIn("AUTO_REVIEW_SMOKE_BIN=/usr/local/bin/auto-review", docker_job)
        self.assertIn("GO_WANT_PRIVDROP_HELPER=1", docker_job)
        self.assertIn("TestDropToGateUIDSubprocess", docker_job)
        self.assertRegex(docker_job, r"\bgo\s+test\s+-c\b[^\n]*\./cmd/auto-review")


def _extract_jobs(workflow_text: str) -> dict[str, str]:
    jobs: dict[str, list[str]] = {}
    in_jobs = False
    current_job = ""
    for line in workflow_text.splitlines():
        if re.match(r"^jobs:\s*(?:#.*)?$", line):
            in_jobs = True
            current_job = ""
            continue
        if in_jobs and line and not line[0].isspace() and not line.startswith("#"):
            break
        if not in_jobs:
            continue
        match = re.match(r"^  ([A-Za-z0-9_-]+):\s*(?:#.*)?$", line)
        if match:
            current_job = match.group(1)
            jobs[current_job] = [line]
        elif current_job:
            jobs[current_job].append(line)
    return {name: "\n".join(lines) for name, lines in jobs.items()}


def _extract_top_block(workflow_text: str, key: str) -> str:
    lines: list[str] = []
    in_block = False
    for line in workflow_text.splitlines():
        if re.match(rf"^{re.escape(key)}:\s*(?:#.*)?$", line):
            in_block = True
            lines.append(line)
            continue
        if in_block and line and not line[0].isspace() and not line.startswith("#"):
            break
        if in_block:
            lines.append(line)
    return "\n".join(lines)


class ReleaseWorkflowTests(unittest.TestCase):
    def test_release_workflow_triggers_permissions_matrix_and_checksums(self) -> None:
        self.assertTrue(RELEASE_WORKFLOW.is_file(), ".github/workflows/release.yml missing")
        text = _read_clean_text(RELEASE_WORKFLOW)

        on_block = _extract_top_block(text, "on")
        self.assertTrue(on_block, "release.yml missing top-level on: trigger")
        self.assertRegex(
            on_block,
            r"(?m)^\s+tags:\s*(?:\n\s+-\s*['\"]?v\*['\"]?|\s*\[['\"]?v\*['\"]?\])",
        )
        self.assertRegex(on_block, r"(?m)^\s+workflow_dispatch:")

        self.assertNotIn("write-all", text)
        top_perms = _extract_top_block(text, "permissions")
        self.assertTrue(top_perms, "release.yml must declare top-level permissions: contents: read")
        self.assertNotIn("write", top_perms, "top-level permissions must not grant write")
        self.assertRegex(top_perms, r"\bcontents:\s*read\b")

        jobs = _extract_jobs(text)
        self.assertTrue(jobs, "release.yml defines no jobs")
        write_jobs = [
            name
            for name, block in jobs.items()
            if re.search(r"(?m)^\s+permissions:\s*(?:\n\s+[a-z-]+:\s*[a-z]+\s*)*?\bcontents:\s*write\b", block)
        ]
        self.assertEqual(len(write_jobs), 1, f"expected contents: write on one release job, got {write_jobs!r}")

        pkg_write_jobs = [
            name
            for name, block in jobs.items()
            if re.search(r"(?m)^\s+permissions:\s*(?:\n\s+[a-z-]+:\s*[a-z]+\s*)*?\bpackages:\s*write\b", block)
        ]
        self.assertEqual(
            len(pkg_write_jobs),
            1,
            f"expected packages: write on one GHCR publish job, got {pkg_write_jobs!r}",
        )
        ghcr_job = jobs[pkg_write_jobs[0]]
        self.assertIn("ghcr.io", ghcr_job, "GHCR publish job must target ghcr.io")
        self.assertTrue(
            "docker/login-action" in ghcr_job or "docker login" in ghcr_job,
            "GHCR publish job must log in to ghcr.io",
        )
        has_build_push_action = "docker/build-push-action" in ghcr_job and bool(
            re.search(r"(?m)^\s+push:\s*true\b", ghcr_job)
        )
        has_docker_cli_push = bool(
            re.search(r"\bdocker\s+build\b", ghcr_job) and re.search(r"\bdocker\s+push\b", ghcr_job)
        )
        self.assertTrue(
            has_build_push_action or has_docker_cli_push,
            "GHCR publish job must build and push the Dockerfile container image",
        )

        self.assertIn("CGO_ENABLED=0", text)
        for token in ("linux", "darwin", "amd64", "arm64", "./cmd/auto-review"):
            self.assertIn(token, text, f"release.yml missing build target detail {token!r}")

        self.assertIn("SHA256SUMS", text)
        self.assertIn("sha256sum", text.lower())
        self.assertTrue(
            "gh release" in text or "action-gh-release" in text,
            "release.yml must attach release assets via gh release or action-gh-release",
        )

    def test_release_workflow_has_readonly_verify_gate(self) -> None:
        text = _read_clean_text(RELEASE_WORKFLOW)
        jobs = _extract_jobs(text)
        self.assertIn("verify", jobs, "release.yml missing verify job")

        verify_job = jobs["verify"]
        self.assertRegex(verify_job, r"(?m)^\s+permissions:\s*\n\s+contents:\s*read\b")
        self.assertNotIn("write", verify_job)
        self.assertIn("scripts/scan.py --tree .", verify_job)
        self.assertRegex(verify_job, r"\bpython3\s+-m\s+unittest\s+discover\s+-s\s+tests\s+-v\b")
        self.assertRegex(verify_job, r"\bgo\s+vet\s+\./\.\.\.")
        self.assertRegex(verify_job, r"\bgo\s+test\s+-race\s+\./\.\.\.")
        self.assertIn("CGO_ENABLED=0", verify_job)
        self.assertIn("auto-review-linux-amd64", verify_job)
        self.assertRegex(
            verify_job,
            r"AUTO_REVIEW_SMOKE_BIN=[^\n]*auto-review-linux-amd64[^\n]*\bgo\s+test\s+-race\s+\./cmd/auto-review\b",
        )

        for publish_job in ("release", "container"):
            self.assertIn(publish_job, jobs, f"release.yml missing {publish_job!r} job")
            self.assertRegex(
                jobs[publish_job],
                r"(?m)^\s+needs:\s*(?:verify|\[\s*verify\s*\])\s*$",
                f"{publish_job} job must declare needs: verify",
            )


if __name__ == "__main__":
    unittest.main()
