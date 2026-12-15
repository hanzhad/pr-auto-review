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


def _assert_structured_result(
    test: unittest.TestCase,
    result: dict,
    *,
    is_error: bool,
) -> dict:
    test.assertIs(result["isError"], is_error)
    test.assertIsInstance(result.get("content"), list)
    test.assertGreaterEqual(len(result["content"]), 1)
    test.assertEqual(result["content"][0]["type"], "text")
    text_payload = json.loads(result["content"][0]["text"])
    test.assertIn("structuredContent", result)
    test.assertIsInstance(result["structuredContent"], dict)
    test.assertEqual(result["structuredContent"], text_payload)
    test.assertIs(text_payload["ok"], not is_error)
    return text_payload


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
        for exact_forbidden in ("up", "down", "unlock-token", "claude-token"):
            self.assertNotIn(exact_forbidden, names)

        by_name = {t["name"]: t for t in tools}
        self.assertTrue(by_name["auto_review_status"]["annotations"]["readOnlyHint"])
        self.assertTrue(by_name["auto_review_list"]["annotations"]["readOnlyHint"])
        self.assertFalse(by_name["auto_review_setup"]["annotations"]["readOnlyHint"])
        self.assertFalse(by_name["auto_review_toggle"]["annotations"]["readOnlyHint"])

    def test_lifecycle_ndjson_and_content_length(self) -> None:
        def fake_runner(argv: list[str], *, timeout: int) -> tuple[int, str, str]:
            if argv == ["status", "--json"]:
                return 0, '{"tokens":[],"harnesses":{}}', ""
            return 1, "", "unexpected call"

        msgs = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}},
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "id": 2, "method": "ping"},
            {"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
            {
                "jsonrpc": "2.0",
                "id": 4,
                "method": "tools/call",
                "params": {"name": "auto_review_status", "arguments": {}},
            },
            {"jsonrpc": "2.0", "id": 5, "method": "unknown/method"},
        ]

        nd_in = io.BytesIO(b"".join((json.dumps(m) + "\n").encode("utf-8") for m in msgs))
        nd_out = io.BytesIO()
        self.assertEqual(auto_review_mcp.serve_stdio(nd_in, nd_out, runner=fake_runner), 0)
        nd_raw = nd_out.getvalue()
        self.assertFalse(nd_raw.startswith(b"\xef\xbb\xbf"))
        self.assertNotIn(b"\r\n", nd_raw)
        nd_resps = [json.loads(line) for line in nd_raw.decode("utf-8").splitlines()]
        self.assertEqual([r["id"] for r in nd_resps], [1, 2, 3, 4, 5])
        self.assertEqual(nd_resps[0]["result"]["serverInfo"]["name"], "pr-auto-review")
        self.assertEqual(nd_resps[1]["result"], {})
        self.assertEqual(len(nd_resps[2]["result"]["tools"]), 4)
        nd_payload = _assert_structured_result(self, nd_resps[3]["result"], is_error=False)
        self.assertEqual(nd_payload["status"], {"tokens": [], "harnesses": {}})
        self.assertEqual(nd_resps[4]["error"]["code"], -32601)

        cl_in = io.BytesIO(b"".join(_encode_cl(m) for m in msgs))
        cl_out = io.BytesIO()
        self.assertEqual(auto_review_mcp.serve_stdio(cl_in, cl_out, runner=fake_runner), 0)
        cl_raw = cl_out.getvalue()
        self.assertFalse(cl_raw.startswith(b"\xef\xbb\xbf"))
        self.assertTrue(cl_raw.startswith(b"Content-Length: "))
        cl_resps = _decode_cl(cl_raw)
        self.assertEqual([r["id"] for r in cl_resps], [1, 2, 3, 4, 5])
        cl_payload = _assert_structured_result(self, cl_resps[3]["result"], is_error=False)
        self.assertEqual(cl_payload["status"], {"tokens": [], "harnesses": {}})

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
                return 0, '{"ok":true,"version":1,"projects":{"acme/webapp":{}}}', ""
            if argv and argv[0] == "setup" and "--json" in argv:
                return (
                    0,
                    json.dumps(
                        {
                            "ok": True,
                            "repo": argv[1],
                            "all": "--all" in argv,
                            "self_review": "--self-review" in argv,
                            "paused": False,
                        }
                    ),
                    "",
                )
            if argv and argv[0] == "pause" and "--json" in argv:
                reason = argv[argv.index("--reason") + 1] if "--reason" in argv else ""
                return (
                    0,
                    json.dumps({"ok": True, "repo": argv[1], "paused": True, "reason": reason}),
                    "",
                )
            if argv and argv[0] == "resume" and "--json" in argv:
                return 0, json.dumps({"ok": True, "repo": argv[1], "paused": False}), ""
            return 1, "", f"missing --json in {argv}"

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
        argv = calls[-1][0]
        self.assertEqual(argv[:2], ["setup", "acme/webapp"])
        self.assertIn("--all", argv)
        self.assertIn("--self-review", argv)
        self.assertIn("--json", argv)
        self.assertEqual(payload["repo"], "acme/webapp")
        self.assertIs(payload["all"], True)
        self.assertIs(payload["self_review"], True)
        parsed_paused = payload.get("paused") if "paused" in payload else payload.get("result", {}).get("paused")
        self.assertIs(parsed_paused, False)

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_setup",
            {"repo": "example/service"},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        argv = calls[-1][0]
        self.assertEqual(argv[:2], ["setup", "example/service"])
        self.assertNotIn("--all", argv)
        self.assertNotIn("--self-review", argv)
        self.assertIn("--json", argv)
        self.assertEqual(payload["repo"], "example/service")

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_toggle",
            {"repo": "acme/webapp", "action": "pause", "reason": "maintenance window"},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        argv = calls[-1][0]
        self.assertEqual(argv[:2], ["pause", "acme/webapp"])
        self.assertIn("--json", argv)
        self.assertIn("--reason", argv)
        self.assertEqual(argv[argv.index("--reason") + 1], "maintenance window")
        parsed_paused = payload.get("paused") if "paused" in payload else payload.get("result", {}).get("paused")
        self.assertIs(parsed_paused, True)

        ok, payload = auto_review_mcp.call_tool(
            "auto_review_toggle",
            {"repo": "acme/webapp", "action": "resume"},
            runner=fake_runner,
        )
        self.assertTrue(ok)
        argv = calls[-1][0]
        self.assertEqual(argv[:2], ["resume", "acme/webapp"])
        self.assertIn("--json", argv)
        parsed_paused = payload.get("paused") if "paused" in payload else payload.get("result", {}).get("paused")
        self.assertIs(parsed_paused, False)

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

        resp = auto_review_mcp.dispatch_message(
            {
                "jsonrpc": "2.0",
                "id": 77,
                "method": "tools/call",
                "params": {"name": "auto_review_setup", "arguments": {"repo": "bad"}},
            },
            runner=fail_if_called,
        )
        assert resp is not None
        err_body = _assert_structured_result(self, resp["result"], is_error=True)
        self.assertIn("error", err_body)
        self.assertFalse(called)

    def test_cli_failure_and_unknown_tool(self) -> None:
        def failing_runner(argv: list[str], *, timeout: int) -> tuple[int, str, str]:
            if argv and argv[0] == "setup":
                return 1, '{"ok":false,"error":"missing token"}', ""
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
        body = _assert_structured_result(self, resp["result"], is_error=True)
        self.assertEqual(body["exit_code"], 2)
        self.assertEqual(body["stderr"], "container not running")

        setup_fail = auto_review_mcp.dispatch_message(
            {
                "jsonrpc": "2.0",
                "id": 10,
                "method": "tools/call",
                "params": {"name": "auto_review_setup", "arguments": {"repo": "acme/webapp"}},
            },
            runner=failing_runner,
        )
        assert setup_fail is not None
        setup_body = _assert_structured_result(self, setup_fail["result"], is_error=True)
        self.assertIn("missing token", json.dumps(setup_body))

        for forbidden_tool in ("unlock_token", "unlock-token", "token", "credential", "login"):
            unknown = auto_review_mcp.dispatch_message(
                {
                    "jsonrpc": "2.0",
                    "id": 11,
                    "method": "tools/call",
                    "params": {"name": forbidden_tool, "arguments": {}},
                },
                runner=failing_runner,
            )
            assert unknown is not None
            self.assertEqual(unknown["error"]["code"], -32602)


class AutoReviewMcpSubprocessTests(unittest.TestCase):
    def _write_fake_bin(self, tmpdir: str) -> Path:
        fake_bin = Path(tmpdir) / "fake-auto-review"
        fake_bin.write_text(
            "#!/usr/bin/env python3\n"
            "import json, sys\n"
            "args = sys.argv[1:]\n"
            "cmd = args[0] if args else ''\n"
            "if cmd == 'status' and '--json' in args:\n"
            "    print(json.dumps({'tokens': ['gh-acme.token'], 'harnesses': {}}))\n"
            "elif cmd == 'list' and '--json' in args:\n"
            "    print(json.dumps({'ok': True, 'version': 1, 'projects': {'acme/webapp': {}}}))\n"
            "elif cmd == 'setup' and '--json' in args:\n"
            "    print(json.dumps({'ok': True, 'repo': args[1], 'all': '--all' in args, 'self_review': '--self-review' in args, 'paused': False}))\n"
            "elif cmd == 'pause' and '--json' in args:\n"
            "    reason = args[args.index('--reason') + 1] if '--reason' in args else ''\n"
            "    print(json.dumps({'ok': True, 'repo': args[1], 'paused': True, 'reason': reason}))\n"
            "elif cmd == 'resume' and '--json' in args:\n"
            "    print(json.dumps({'ok': True, 'repo': args[1], 'paused': False}))\n"
            "else:\n"
            "    sys.stderr.write('unsupported or missing --json: ' + repr(args) + '\\n')\n"
            "    raise SystemExit(1)\n",
            encoding="utf-8",
        )
        fake_bin.chmod(fake_bin.stat().st_mode | stat.S_IXUSR)
        return fake_bin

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
            fake_bin = self._write_fake_bin(tmpdir)
            env = os.environ.copy()
            env["AUTO_REVIEW_BIN"] = str(fake_bin)
            requests = [
                {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}},
                {"jsonrpc": "2.0", "method": "notifications/initialized"},
                {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
                {
                    "jsonrpc": "2.0",
                    "id": 3,
                    "method": "tools/call",
                    "params": {"name": "auto_review_status", "arguments": {}},
                },
                {
                    "jsonrpc": "2.0",
                    "id": 4,
                    "method": "tools/call",
                    "params": {
                        "name": "auto_review_setup",
                        "arguments": {"repo": "acme/webapp", "all": True},
                    },
                },
                {
                    "jsonrpc": "2.0",
                    "id": 5,
                    "method": "tools/call",
                    "params": {
                        "name": "auto_review_toggle",
                        "arguments": {"repo": "acme/webapp", "action": "pause", "reason": "hold"},
                    },
                },
                {
                    "jsonrpc": "2.0",
                    "id": 6,
                    "method": "tools/call",
                    "params": {
                        "name": "auto_review_toggle",
                        "arguments": {"repo": "acme/webapp", "action": "resume"},
                    },
                },
                {
                    "jsonrpc": "2.0",
                    "id": 7,
                    "method": "tools/call",
                    "params": {"name": "unlock-token", "arguments": {}},
                },
            ]
            raw_in = "".join(json.dumps(req) + "\n" for req in requests)
            proc = subprocess.run(
                [str(REPO_ROOT / "bin" / "auto-review"), "mcp"],
                input=raw_in,
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            lines = [json.loads(line) for line in proc.stdout.splitlines() if line.strip()]
            self.assertEqual([r["id"] for r in lines], [1, 2, 3, 4, 5, 6, 7])
            tool_names = {t["name"] for t in lines[1]["result"]["tools"]}
            self.assertEqual(
                tool_names,
                {"auto_review_status", "auto_review_list", "auto_review_setup", "auto_review_toggle"},
            )
            status_payload = _assert_structured_result(self, lines[2]["result"], is_error=False)
            self.assertEqual(status_payload["status"]["tokens"], ["gh-acme.token"])
            setup_payload = _assert_structured_result(self, lines[3]["result"], is_error=False)
            self.assertEqual(setup_payload["repo"], "acme/webapp")
            pause_payload = _assert_structured_result(self, lines[4]["result"], is_error=False)
            self.assertEqual(pause_payload["repo"], "acme/webapp")
            resume_payload = _assert_structured_result(self, lines[5]["result"], is_error=False)
            self.assertEqual(resume_payload["repo"], "acme/webapp")
            self.assertEqual(lines[6]["error"]["code"], -32602)

    def test_bin_mcp_content_length_framing(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            fake_bin = self._write_fake_bin(tmpdir)
            env = os.environ.copy()
            env["AUTO_REVIEW_BIN"] = str(fake_bin)
            requests = [
                {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}},
                {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
                {
                    "jsonrpc": "2.0",
                    "id": 3,
                    "method": "tools/call",
                    "params": {
                        "name": "auto_review_setup",
                        "arguments": {"repo": "example/app", "self_review": True},
                    },
                },
            ]
            raw_in = b"".join(_encode_cl(req) for req in requests)
            proc = subprocess.run(
                [str(REPO_ROOT / "bin" / "auto-review"), "mcp"],
                input=raw_in,
                capture_output=True,
                env=env,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr.decode("utf-8", errors="replace"))
            self.assertFalse(proc.stdout.startswith(b"\xef\xbb\xbf"))
            self.assertTrue(proc.stdout.startswith(b"Content-Length: "))
            resps = _decode_cl(proc.stdout)
            self.assertEqual([r["id"] for r in resps], [1, 2, 3])
            setup_payload = _assert_structured_result(self, resps[2]["result"], is_error=False)
            self.assertEqual(setup_payload["repo"], "example/app")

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
                "    print('{\"ok\":true,\"version\":1,\"projects\":{}}')\n"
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
                _assert_structured_result(self, resp1["result"], is_error=False)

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
                _assert_structured_result(self, resp2["result"], is_error=False)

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
