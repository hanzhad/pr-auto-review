import importlib.util
import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
SCAN_PATH = ROOT / "scripts" / "scan.py"
WORKFLOWS_DIR = ROOT / ".github" / "workflows"
USES_RE = re.compile(r"^\s*(?:-\s*)?uses:\s*['\"]?([^'\"\s#]+)['\"]?")
PINNED_SHA_RE = re.compile(r"^[^@]+@[0-9a-f]{40}$")


class SmokeTest(unittest.TestCase):
    def test_scan_script_loads(self):
        self.assertTrue(SCAN_PATH.is_file(), "scripts/scan.py missing")
        spec = importlib.util.spec_from_file_location("scan", SCAN_PATH)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        for attr in ("categories", "scan_tree", "scan_history"):
            self.assertTrue(callable(getattr(mod, attr, None)), f"missing {attr}")

    def test_workflow_uses_pinned_to_40_char_sha(self):
        workflows = sorted(WORKFLOWS_DIR.glob("*.yml"))
        self.assertTrue(workflows, "no workflow files found under .github/workflows")
        unpinned = []
        found_uses = 0
        for wf in workflows:
            for lineno, line in enumerate(wf.read_text(encoding="utf-8").splitlines(), 1):
                match = USES_RE.match(line)
                if not match:
                    continue
                found_uses += 1
                ref = match.group(1)
                if not PINNED_SHA_RE.fullmatch(ref):
                    unpinned.append(f"{wf.name}:{lineno}: {ref}")
        self.assertGreater(found_uses, 0, "expected at least one workflow uses: reference")
        self.assertEqual(
            unpinned,
            [],
            f"workflow uses: references must pin @[0-9a-f]{{40}}: {unpinned}",
        )


if __name__ == "__main__":
    unittest.main()
