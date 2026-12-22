"""Check mandatory test gates with synthetic events and disposable test modules."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import check_acceptance
import integration
from fixture_env import clean_environment


class Gates(unittest.TestCase):
    def test_named_events(self):
        for suite, names in integration.REQUIRED.items():
            for mode in ("pass", "missing", "skip", "fail"):
                events = [json.dumps(dict(Test=n, Action=mode if i == 0 else "pass"))
                          for i, n in enumerate(names) if i or mode != "missing"]
                run = subprocess.run([sys.executable, "-B", integration.__file__, suite, "--check-stdin"],
                                     text=True, input="\n".join(events), capture_output=True)
                self.assertEqual(run.returncode == 0, mode == "pass", (suite, mode))

    def test_offline_gate(self):
        with tempfile.TemporaryDirectory() as tmp:
            for name in ("check_acceptance.py", "fixture_env.py"):
                shutil.copy(Path(__file__).with_name(name), tmp)
            for mode in ("pass", "empty", "missing", "skip", "fail"):
                methods = sorted(check_acceptance.REQUIRED)
                if mode == "empty":
                    methods = []
                elif mode == "missing":
                    methods.pop()
                body = "import unittest\nclass Acceptance(unittest.TestCase):\n    pass\n"
                for method in methods:
                    body += f"    def {method}(self): pass\n"
                if mode in ("skip", "fail"):
                    suffix = "self.skipTest('skip')" if mode == "skip" else "self.fail()"
                    body += "    def test_new(self): " + suffix + "\n"
                Path(tmp, "test_cdb_acceptance.py").write_text(body)
                run = subprocess.run([sys.executable, "-B", "check_acceptance.py"], cwd=tmp, capture_output=True)
                self.assertEqual(run.returncode == 0, mode == "pass", mode)

    def test_isolated_timeout(self):
        injected = dict(MYSQL_BACKUP_SYNC_ACCEPTANCE_URL="invalid", MYSQL_BACKUP_SYNC_CRASH_CONFIG="bad",
                        MYSQL_PWD="fixture", TENCENTCLOUD_SECRET_KEY="invalid", DOCKER_HOST="invalid")
        with mock.patch.dict(os.environ, injected), mock.patch.object(integration.signal, "signal"), \
                mock.patch.object(integration.os, "killpg") as kill, \
                mock.patch.object(subprocess, "run"), mock.patch.object(subprocess, "Popen") as spawn, \
                mock.patch.object(subprocess, "check_output", return_value="") as listings:
            self.assertFalse(set(clean_environment()).intersection(injected))
            child = spawn.return_value
            child.poll.return_value = None
            child.communicate.side_effect = subprocess.TimeoutExpired("fixture", 1)
            with self.assertRaises(subprocess.TimeoutExpired):
                integration.run("logical")
            kill.assert_called_once_with(child.pid, integration.signal.SIGKILL)
            env = spawn.call_args.kwargs["env"]
            self.assertFalse(set(env).intersection(injected))
            label = env["MYSQL_BACKUP_SYNC_FIXTURE_LABEL"]
            self.assertRegex(label, r"^mysql-backup-sync\.run=[a-f0-9]{32}$")
            self.assertEqual(len(listings.call_args_list), 2)
            for call in listings.call_args_list:
                self.assertEqual(call.args[0][-2:], ["--filter", "label=" + label])
