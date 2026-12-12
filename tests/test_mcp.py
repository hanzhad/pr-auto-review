#!/usr/bin/env python3
"""Unit and subprocess tests for mcp/auto_review_mcp.py and bin/auto-review mcp."""

from __future__ import annotations

import io
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO_ROOT / "mcp"))

import auto_review_mcp  # noqa: E402


def _encode_cl(msg: dict) -> bytes:
    body = json.dumps(msg).encode("utf-8")
    return f"Content-Length: {len(body)}\r\n\r\n".encode("ascii") + body


def _decode_cl(raw: bytes) -> list[dict]:
    out = []
    stream = io.BytesIO(raw)
    while True:
        framed = auto_review_mcp.read_frame(stream)
        if framed is None:
            return out
        _, body = framed
        out.append(json.loads(body.decode("utf-8")))


class AutoReviewMcpUnitTests(unittest.TestCase):
    def test_tool_list_is_strictly_non_secret(self) -> None:
        tools = auto_review_mcp.get_tools()
        names = {t["name"] for t in tools}
        self.assertEqual(
            names,
            {
                "auto_review_status",
                "auto_review_list",
                "auto_review_setup",
                "auto_review_toggle",
            },
        )
        for forbidden in ("unlock", "token", "credential", "login", "tick", "set_global"):
            for name in names:
                self.assertNotIn(forbidden, name)

    def test_lifecycle_ndjson_and_content_length(self) -> None:
        msgs = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}},
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "id": 2, "method": "ping"},
            {"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
            {"jsonrpc": "2.0", "id": 4, "method": "unknown/method"},
        ]

        nd_in = io.BytesIO(b"".join((json.dumps(m) + "\n").encode("utf-8") for m in msgs))
        nd_out = io.BytesIO()
        self.assertEqual(auto_review_mcp.serve_stdio(nd_in, nd_out), 0)
        nd_resps = [json.loads(line) for line in nd_out.getvalue().decode("utf-8").splitlines()]
        self.assertEqual([r["id"] for r in nd_resps], [1, 2, 3, 4])
        self.assertEqual(nd_resps[0]["result"]["serverInfo"]["name"], "pr-auto-review")
        self.assertEqual(nd_resps[1]["result"], {})
        self.assertEqual(len(nd_resps[2]["result"]["tools"]), 4)
        self.assertEqual(nd_resps[3]["error"]["code"], -32601)

        cl_in = io.BytesIO(b"".join(_encode_cl(m) for m in msgs))
        cl_out = io.BytesIO()
        self.assertEqual(auto_review_mcp.serve_stdio(cl_in, cl_out), 0)
        cl_resps = _decode_cl(cl_out.getvalue())
        self.assertEqual([r["id"] for r in cl_resps], [1, 2, 3, 4])

    def test_parse_error_returns_jsonrpc_32700(self) -> None:
        nd_in = io.BytesIO(b"{not-json\n")
        nd_out = io.BytesIO()
        self.assertEqual(auto_review_mcp.serve_stdio(nd_in, nd_out), 0)
        resp = json.loads(nd_out.getvalue().decode("utf-8"))
        self.assertEqual(resp["error"]["code"], -32700)

    def test_argv_forwarding_and_json_parsing(self) -> None:
        calls: list[tuple[list[str], int]] = []

        def fake_runner(argv: list[str], *, timeout: int) -> tuple[int, str, str]:
            calls.append((argv, timeout))
            if argv == ["status", "--json"]:
                return 0, '{"tokens":[],"harnesses":{}}', ""
            if argv == ["list", "--json"]:
                return 0, '{"version":1,"projects":{"acme/webapp":{}}}', ""
            return 0, "ok: " + " ".join(argv), ""

        ok, payload = auto_review_mcp.call_tool("auto_review_status", {}, runner=fake_runner)
        self.assertTrue(ok)
        self.assertEqual(payload["status"], {"tokens": [], "harnesses": {}})

        ok, payload = auto_review_mcp.call_tool("auto_review_list", {}, runner=fake_runner)
        self.assertTrue(ok)
        self.assertIn("acme/webapp", payload["registry"]["projects"])

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_setup",
            {"repo": "acme/webapp", "all": True, "self_review": True},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        self.assertEqual(calls[-1][0], ["setup", "acme/webapp", "--all", "--self-review"])

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_setup",
            {"repo": "example/service"},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        self.assertEqual(calls[-1][0], ["setup", "example/service"])

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_toggle",
            {"repo": "acme/webapp", "action": "pause", "reason": "maintenance window"},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        self.assertEqual(
            calls[-1][0],
            ["pause", "acme/webapp", "--reason", "maintenance window"],
        )

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_toggle",
            {"repo": "acme/webapp", "action": "resume"},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        self.assertEqual(calls[-1][0], ["resume", "acme/webapp"])

    def test_input_validation_rejects_unsafe_inputs(self) -> None:
        called = False

        def fail_if_called(argv: list[str], *, timeout: int) -> tuple[int, str, str]:
            nonlocal called
            called = True
            return 0, "", ""

        for bad_repo in ("-flag/x", "acme/-flag", "../x", "acme/..", "noslash", "a/b/c", "acme/bad repo"):
            ok, payload = auto_review_mcp.call_tool(
                "auto_review_setup",
                {"repo": bad_repo},
                runner=fail_if_called,
            )
            self.assertFalse(ok, bad_repo)
            self.assertIn("error", payload)

        for bad_args in (
            ("auto_review_setup", {"repo": "acme/webapp", "all": "true"}),
            ("auto_review_setup", {"repo": "acme/webapp", "self_review": 1}),
            ("auto_review_toggle", {"repo": "acme/webapp", "action": "delete"}),
            ("auto_review_toggle", {"repo": "acme/webapp", "action": "resume", "reason": "why"}),
            ("auto_review_toggle", {"repo": "acme/webapp", "action": "pause", "reason": "line1\nline2"}),
            ("auto_review_toggle", {"repo": "acme/webapp", "action": "pause", "reason": "x" * 201}),
            ("auto_review_status", {"extra": 1}),
        ):
            ok, payload = auto_review_mcp.call_tool(bad_args[0], bad_args[1], runner=fail_if_called)
            self.assertFalse(ok, str(bad_args))
            self.assertIn("error", payload)

        self.assertFalse(called)

    def test_cli_failure_and_unknown_tool(self) -> None:
        def failing_runner(argv: list[str], *, timeout: int) -> tuple[int, str, str]:
            return 2, "", "container not running"

        resp = auto_review_mcp.dispatch_message(
            {
                "jsonrpc": "2.0",
                "id": 9,
                "method": "tools/call",
                "params": {"name": "auto_review_status", "arguments": {}},
            },
            runner=failing_runner,
        )
        assert resp is not None
        self.assertTrue(resp["result"]["isError"])
        body = json.loads(resp["result"]["content"][0]["text"])
        self.assertEqual(body["exit_code"], 2)
        self.assertEqual(body["stderr"], "container not running")

        unknown = auto_review_mcp.dispatch_message(
            {
                "jsonrpc": "2.0",
                "id": 10,
                "method": "tools/call",
                "params": {"name": "unlock_token", "arguments": {}},
            },
            runner=failing_runner,
        )
        assert unknown is not None
        self.assertEqual(unknown["error"]["code"], -32602)


class AutoReviewMcpSubprocessTests(unittest.TestCase):
    def test_bin_help_and_mcp_subprocess(self) -> None:
        help_proc = subprocess.run(
            [str(REPO_ROOT / "bin" / "auto-review"), "--help"],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(help_proc.returncode, 0)
        self.assertIn("mcp", help_proc.stdout)

        with tempfile.TemporaryDirectory() as tmpdir:
            fake_bin = Path(tmpdir) / "fake-auto-review"
            fake_bin.write_text(
                "#!/usr/bin/env bash\n"
                "case \"$1\" in\n"
                "  status) echo '{\"tokens\":[\"gh-acme.token\"],\"harnesses\":{}}' ;;\n"
                "  list) echo '{\"version\":1,\"projects\":{\"acme/webapp\":{}}}' ;;\n"
                "  setup) echo \"setup $*\" ;;\n"
                "  pause|resume) echo \"$*\" ;;\n"
                "  *) exit 1 ;;\n"
                "esac\n",
                encoding="utf-8",
            )
            fake_bin.chmod(fake_bin.stat().st_mode | stat.S_IXUSR)

            env = os.environ.copy()
            env["AUTO_REVIEW_BIN"] = str(fake_bin)
            requests = (
                json.dumps({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}}) + "\n"
                + json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized"}) + "\n"
                + json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/list"}) + "\n"
                + json.dumps(
                    {
                        "jsonrpc": "2.0",
                        "id": 3,
                        "method": "tools/call",
                        "params": {"name": "auto_review_status", "arguments": {}},
                    }
                )
                + "\n"
            )
            proc = subprocess.run(
                [str(REPO_ROOT / "bin" / "auto-review"), "mcp"],
                input=requests,
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            lines = [json.loads(line) for line in proc.stdout.splitlines() if line.strip()]
            self.assertEqual([r["id"] for r in lines], [1, 2, 3])
            status_payload = json.loads(lines[2]["result"]["content"][0]["text"])
            self.assertTrue(status_payload["ok"])
            self.assertEqual(status_payload["status"]["tokens"], ["gh-acme.token"])

    def test_child_stdin_isolated_to_devnull_across_requests(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            fake_bin = Path(tmpdir) / "check-stdin-auto-review"
            fake_bin.write_text(
                "#!/usr/bin/env python3\n"
                "import os, sys\n"
                "st0 = os.fstat(0)\n"
                "st_null = os.stat(os.devnull)\n"
                "if (st0.st_dev, st0.st_ino) != (st_null.st_dev, st_null.st_ino):\n"
                "    sys.stderr.write('child stdin is not /dev/null\\n')\n"
                "    raise SystemExit(9)\n"
                "cmd = sys.argv[1] if len(sys.argv) > 1 else ''\n"
                "if cmd == 'status':\n"
                "    print('{\"tokens\":[],\"harnesses\":{}}')\n"
                "elif cmd == 'list':\n"
                "    print('{\"version\":1,\"projects\":{}}')\n"
                "else:\n"
                "    raise SystemExit(1)\n",
                encoding="utf-8",
            )
            fake_bin.chmod(fake_bin.stat().st_mode | stat.S_IXUSR)

            env = os.environ.copy()
            env["AUTO_REVIEW_BIN"] = str(fake_bin)
            proc = subprocess.Popen(
                [str(REPO_ROOT / "bin" / "auto-review"), "mcp"],
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                env=env,
            )
            try:
                assert proc.stdin is not None and proc.stdout is not None
                req1 = {
                    "jsonrpc": "2.0",
                    "id": 11,
                    "method": "tools/call",
                    "params": {"name": "auto_review_status", "arguments": {}},
                }
                proc.stdin.write(json.dumps(req1) + "\n")
                proc.stdin.flush()
                line1 = proc.stdout.readline()
                resp1 = json.loads(line1)
                self.assertEqual(resp1["id"], 11)
                self.assertFalse(resp1["result"]["isError"])
                self.assertTrue(json.loads(resp1["result"]["content"][0]["text"])["ok"])

                req2 = {
                    "jsonrpc": "2.0",
                    "id": 12,
                    "method": "tools/call",
                    "params": {"name": "auto_review_list", "arguments": {}},
                }
                proc.stdin.write(json.dumps(req2) + "\n")
                proc.stdin.flush()
                line2 = proc.stdout.readline()
                resp2 = json.loads(line2)
                self.assertEqual(resp2["id"], 12)
                self.assertFalse(resp2["result"]["isError"])
                self.assertTrue(json.loads(resp2["result"]["content"][0]["text"])["ok"])

                proc.stdin.close()
                rc = proc.wait(timeout=10)
                stderr = proc.stderr.read() if proc.stderr is not None else ""
                self.assertEqual(rc, 0, stderr)
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait(timeout=5)


if __name__ == "__main__":
    unittest.main()
