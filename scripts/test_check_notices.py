"""Exercise the same offline command used by CI in disposable modules."""
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


class NoticeCheck(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        (self.root / "scripts").mkdir()
        self.script = self.root / "scripts/check_notices.py"
        shutil.copy(Path(__file__).with_name("check_notices.py"), self.script)
        self.mod = self.root / "go.mod"
        self.mod.write_text(
            "module example.org/app\n\ngo 1.26.0\n"
            "require example.org/sdk/v2 v2.1.0\n"
            "require (\n example.org/common v1.0.1 // indirect\n)\n"
        )
        self.notices = self.root / "THIRD_PARTY_NOTICES.md"
        self.rows = "- `example.org/sdk/v2` v2.1.0\n- `example.org/common` v1.0.1\n"
        self.notices.write_text(self.rows)

    def check(self, success, *messages):
        run = subprocess.run([sys.executable, "-B", self.script], cwd=self.root.parent,
                             env=dict(os.environ, GOPROXY="off", GOWORK="off"),
                             capture_output=True, text=True)
        self.assertEqual(run.returncode == 0, success, run.stdout + run.stderr)
        for msg in messages:
            self.assertIn(msg, run.stderr)

    def test_consistent_then_upgrade(self):
        self.check(True)
        self.mod.write_text(self.mod.read_text().replace("v2.1.0", "v2.1.10"))
        self.check(False, "example.org/sdk/v2", "v2.1.0", "v2.1.10")
        self.assertEqual(self.notices.read_text(), self.rows)
        self.notices.write_text(self.rows.replace("v2.1.0", "v2.1.10"))
        self.check(True)

    def test_missing_and_obsolete(self):
        self.notices.write_text(self.rows.replace("example.org/common", "example.org/old")
                                + "```text\n- `example.org/common` v1.0.1\n```\n")
        self.check(False, "缺少", "example.org/common", "多余", "example.org/old")

    def test_duplicate_or_invalid_row(self):
        self.notices.write_text(self.rows + self.rows)
        self.check(False, "重复", "example.org/sdk/v2")
        self.notices.write_text(self.rows + "- `example.org/old`\n")
        self.check(False, "格式")

    def test_missing_notice(self):
        self.notices.rename(self.root / "other.md")
        self.check(False, "THIRD_PARTY_NOTICES.md")

    def test_invalid_manifest(self):
        self.mod.write_text("not a module\n")
        self.check(False, "go.mod")
