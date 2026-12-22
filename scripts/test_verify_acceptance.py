import copy
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import unittest

import test_cdb_acceptance as fixture


class Verify(unittest.TestCase):
    def test_offline_evidence(self):
        sample = fixture.Acceptance()
        sample.setUp()
        self.addCleanup(sample.doCleanups)
        sample.prepare_replay()
        sample.write("mode", "waiting")
        sample.invoke("replay", "--live", code=3)
        path = sample.root / "acceptance/evidence.json"
        waiting = json.loads(path.read_bytes())
        sample.write("mode", "")
        sample.invoke("replay", "--live")
        data = json.loads(path.read_bytes())
        package = next(sample.dist.glob("*.tar.gz"))
        original = package.read_bytes()
        script = Path(__file__).with_name("verify_acceptance.py")

        def verify(report, code, label):
            proof = sample.root / "review.json"
            proof.write_text(json.dumps(report))
            files = [proof, path, *sample.dist.iterdir()]
            before = [hashlib.sha256(p.read_bytes()).digest() for p in files]
            proc = subprocess.run([sys.executable, "-B", script, proof, "--dist", sample.dist],
                                  text=True, capture_output=True, env={}, timeout=5)
            self.assertEqual(proc.returncode, code, (label, proc.stdout, proc.stderr))
            self.assertIn(label, proc.stdout)
            self.assertIn("Bark 实收未验证", proc.stdout)
            self.assertEqual(proc.stderr, "")
            self.assertNotIn(fixture.REDACTION_MARKER, proc.stdout)
            self.assertNotIn(str(sample.root), proc.stdout)
            self.assertEqual(before, [hashlib.sha256(p.read_bytes()).digest() for p in files])

        verify(waiting, 3, "等待")
        verify(data, 4, "演练")
        older = copy.deepcopy(data)
        del older["format_version"]
        verify(older, 5, "旧证据")
        verify(dict(data, format_version=42), 1, "格式版本")
        data["environment"]["候选来源"] = "候选构建"
        verify(data, 4, "演练")
        sample.write("dist/build-info.txt", "commit " + fixture.COMMIT + "\n")
        data.pop("bark")
        verify(data, 0, "材料一致")
        verify(dict(data, simulation=True), 4, "演练")
        verify(dict(data, facts={}), 1, "字段缺失")
        for keys, value, label in [
                (("environment", "提交"), "f"*40, "提交"),
                (("environment", "包名"), "../" + fixture.REDACTION_MARKER, "包名"),
                (("environment", "平台"), "wrong", "平台"),
                (("facts", "backup", "id_matched"), False, "全量"),
                (("facts", "A", "count_diff"), 1, "差异"),
                (("facts", "B", "schema_diff"), 1, "差异"),
                (("facts", "B", "key_diff"), 1, "差异"),
                (("facts", "batches", 0, "files"), 2, "连续性"),
                (("facts", "source_boundary"), data["facts"]["S0"][:-3] + "300", "覆盖"),
                (("facts", "gtid_subset"), False, "GTID"),
                (("facts", "repeat_unchanged"), False, "复跑"),
                (("events",), data["events"][::-1], "回放结果"),
                (("events", 0, "exit"), 1, "失败事件"),
                (("exit",), 1, "运行失败")]:
            bad = copy.deepcopy(data)
            target = bad
            for key in keys[:-1]:
                target = target[key]
            target[keys[-1]] = value
            verify(bad, 1, label)
        package.write_bytes(original + b"x")
        verify(data, 1, "SHA256")
        outside = sample.root / "outside"
        package.rename(outside)
        outside.write_bytes(original)
        package.symlink_to(outside)
        verify(data, 1, "路径")
