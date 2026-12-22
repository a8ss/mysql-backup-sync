"""Exercise the trusted PR updater using API fixtures and real offline go.mod parsing."""
import base64
from copy import deepcopy
import unittest
from unittest.mock import call, patch

import sync_dependabot_notices as notices


REPO = "example/app"
BRANCH = "dependabot/go_modules/example.org/sdk-1.2.0"
SHA = "a" * 40
NEW = "b" * 40
BOT = {"login": "dependabot[bot]"}
RUN = {"event": "pull_request", "actor": BOT, "head_repository": {"full_name": REPO},
       "head_branch": BRANCH, "head_sha": SHA}
PR = {"number": 7, "state": "open", "user": BOT,
      "base": {"repo": {"full_name": REPO}, "ref": "main"},
      "head": {"repo": {"full_name": REPO}, "ref": BRANCH, "sha": SHA}}


class Sync(unittest.TestCase):
    def setUp(self):
        self.mod = "module example.org/app\nrequire example.org/sdk v1.2.0\n"
        self.original = "- `example.org/sdk` v1.1.0\n"
        self.pr = deepcopy(PR)
        self.files = [{"filename": name, "status": "modified"} for name in ("go.mod", "go.sum")]
        self.change = None
        api = patch.object(notices, "api", side_effect=self.request)
        self.api = api.start()
        self.addCleanup(api.stop)
        dispatch = patch.object(notices, "dispatch")
        self.dispatch = dispatch.start()
        self.addCleanup(dispatch.stop)

    def request(self, endpoint, payload=None):
        if endpoint.startswith(f"repos/{REPO}/pulls?"):
            return [self.pr]
        if endpoint == f"repos/{REPO}/pulls/7/files":
            return self.files
        if endpoint == "graphql":
            self.change = payload["variables"]["input"]
            return {"data": {"createCommitOnBranch": {"commit": {"oid": NEW}}}}
        for name, text in (("go.mod", self.mod), ("THIRD_PARTY_NOTICES.md", self.original)):
            if endpoint == f"repos/{REPO}/contents/{name}?ref={SHA}":
                return {"type": "file", "encoding": "base64",
                        "content": base64.b64encode(text.encode()).decode()}
        self.fail(endpoint)

    def test_commit_only_notice_on_expected_head_then_dispatch(self):
        notices.sync(REPO, RUN)
        self.assertEqual(self.change["branch"], {"repositoryNameWithOwner": REPO, "branchName": BRANCH})
        self.assertEqual(self.change["expectedHeadOid"], SHA)
        self.assertIn("[dependabot skip]", self.change["message"]["headline"])
        self.assertEqual(self.change["fileChanges"], {"additions": [{
            "path": "THIRD_PARTY_NOTICES.md",
            "contents": base64.b64encode(b"- `example.org/sdk` v1.2.0\n").decode(),
        }]})
        self.dispatch.assert_called_once_with(REPO, BRANCH, NEW)

    def test_noop_and_missing_module_never_write(self):
        self.original = self.original.replace("1.1.0", "1.2.0")
        notices.sync(REPO, RUN)
        self.mod += "require example.org/new v1.0.0\n"
        with self.assertRaisesRegex(ValueError, "缺少"):
            notices.sync(REPO, RUN)
        self.assertIsNone(self.change)
        self.dispatch.assert_not_called()

    def test_unrelated_events_and_dispatch_cannot_recurse(self):
        for fields in ({"event": "workflow_dispatch"}, {"event": "push"},
                       {"actor": {"login": "other"}}, {"head_repository": {"full_name": "fork/app"}},
                       {"head_branch": "dependabot/github_actions/checkout-7"}):
            notices.sync(REPO, dict(RUN, **fields))
        self.api.assert_not_called()
        self.dispatch.assert_not_called()

    def test_revalidate_live_pr(self):
        for fields in ({"head": dict(PR["head"], sha=NEW)}, {"state": "closed"},
                       {"head": dict(PR["head"], repo={"full_name": "fork/app"})},
                       {"user": {"login": "other"}}, {"base": dict(PR["base"], ref="release")}):
            self.pr = dict(PR, **fields)
            notices.sync(REPO, RUN)
        self.pr = PR
        self.files.append({"filename": ".github/workflows/ci.yml", "status": "modified"})
        with self.assertRaisesRegex(ValueError, "人工"):
            notices.sync(REPO, RUN)
        self.assertIsNone(self.change)
        self.dispatch.assert_not_called()

    def test_conflicting_commit_cannot_dispatch(self):
        with patch.object(notices, "commit", side_effect=RuntimeError("head changed")):
            with self.assertRaisesRegex(RuntimeError, "head changed"):
                notices.sync(REPO, RUN)
        self.dispatch.assert_not_called()


class Dispatch(unittest.TestCase):
    @patch("sync_dependabot_notices.subprocess.run")
    def test_both_workflows_even_if_first_fails(self, run):
        run.return_value.returncode = 1
        with self.assertRaisesRegex(RuntimeError, "ci.yml, integration.yml"):
            notices.dispatch(REPO, BRANCH, NEW)
        self.assertEqual(run.call_args_list, [
            call(["gh", "workflow", "run", name, "--repo", REPO,
                  "--ref", BRANCH, "-f", f"expected_sha={NEW}"])
            for name in ("ci.yml", "integration.yml")
        ])
