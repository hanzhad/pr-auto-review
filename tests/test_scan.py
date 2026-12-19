import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
SCAN_PATH = REPO_ROOT / "scripts" / "scan.py"
ALLOWED_NOREPLY = "12345+user@users.noreply.github.com"
DISALLOWED_EMAIL = "private" + "@" + "corp.invalid"
DENY_NAME = "Synthetic Name"


def _git(cwd: Path, *args: str, env: dict[str, str] | None = None) -> None:
    proc = subprocess.run(
        ["git", *args],
        cwd=cwd,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        raise AssertionError(f"git {' '.join(args)} failed: {proc.stderr}")


class ScanHistoryCoAuthorTests(unittest.TestCase):
    def _init_repo_with_commit(
        self, repo_dir: Path, message: str, file_content: str = "hello\n"
    ) -> Path:
        _git(repo_dir, "init", "-b", "main")
        _git(repo_dir, "config", "user.name", DENY_NAME)
        _git(repo_dir, "config", "user.email", ALLOWED_NOREPLY)
        target = repo_dir / "README.txt"
        target.write_text(file_content, encoding="utf-8")
        _git(repo_dir, "add", "README.txt")
        env = os.environ.copy()
        env["GIT_AUTHOR_NAME"] = DENY_NAME
        env["GIT_AUTHOR_EMAIL"] = ALLOWED_NOREPLY
        env["GIT_COMMITTER_NAME"] = DENY_NAME
        env["GIT_COMMITTER_EMAIL"] = ALLOWED_NOREPLY
        _git(repo_dir, "commit", "--no-gpg-sign", "-m", message, env=env)
        deny_file = repo_dir.parent / "deny.txt"
        deny_file.write_text(DENY_NAME + "\n", encoding="utf-8")
        return deny_file

    def _run_scan(
        self, cwd: Path, args: list[str]
    ) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [sys.executable, str(SCAN_PATH), *args],
            cwd=cwd,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_coauthor_trailer_with_allowed_email_exempts_display_name(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo_dir = Path(tmp) / "repo"
            repo_dir.mkdir()
            message = (
                "feat: add squash commit\n\n"
                f"Co-authored-by: {DENY_NAME} <{ALLOWED_NOREPLY}>\n"
            )
            deny_file = self._init_repo_with_commit(repo_dir, message)
            proc = self._run_scan(
                repo_dir, ["--history", "--deny-file", str(deny_file)]
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("findings: 0", proc.stdout)

    def test_coauthor_trailer_with_non_allowed_email_reports_findings(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo_dir = Path(tmp) / "repo"
            repo_dir.mkdir()
            message = (
                "feat: add commit\n\n"
                f"Co-authored-by: {DENY_NAME} <{DISALLOWED_EMAIL}>\n"
            )
            deny_file = self._init_repo_with_commit(repo_dir, message)
            proc = self._run_scan(
                repo_dir, ["--history", "--deny-file", str(deny_file)]
            )
            self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
            self.assertIn("[message]:3: email", proc.stdout)
            self.assertIn("[message]:3: deny-list entry 1", proc.stdout)

    def test_deny_name_in_commit_body_still_reports_finding(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo_dir = Path(tmp) / "repo"
            repo_dir.mkdir()
            message = f"feat: add commit\n\nMentions {DENY_NAME} in body.\n"
            deny_file = self._init_repo_with_commit(repo_dir, message)
            proc = self._run_scan(
                repo_dir, ["--history", "--deny-file", str(deny_file)]
            )
            self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
            self.assertIn("[message]:3: deny-list entry 1", proc.stdout)

    def test_coauthor_trailer_in_tree_file_still_reports_finding(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo_dir = Path(tmp) / "repo"
            repo_dir.mkdir()
            trailer_line = f"Co-authored-by: {DENY_NAME} <{ALLOWED_NOREPLY}>\n"
            deny_file = self._init_repo_with_commit(
                repo_dir, "feat: add file\n", file_content=trailer_line
            )
            proc = self._run_scan(
                repo_dir, ["--tree", str(repo_dir), "--deny-file", str(deny_file)]
            )
            self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
            self.assertIn("README.txt:1: deny-list entry 1", proc.stdout)

    def test_coauthor_trailer_with_embedded_private_email_reports_finding(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo_dir = Path(tmp) / "repo"
            repo_dir.mkdir()
            message = (
                "feat: add commit\n\n"
                f"Co-authored-by: {DISALLOWED_EMAIL} <{ALLOWED_NOREPLY}>\n"
            )
            deny_file = self._init_repo_with_commit(repo_dir, message)
            proc = self._run_scan(
                repo_dir, ["--history", "--deny-file", str(deny_file)]
            )
            self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
            self.assertIn("[message]:3: email", proc.stdout)


if __name__ == "__main__":
    unittest.main()
