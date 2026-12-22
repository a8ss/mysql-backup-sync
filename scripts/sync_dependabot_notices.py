"""Update a Dependabot PR via GitHub's API from a trusted workflow_run checkout."""
import base64
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.parse import urlencode

from check_notices import NOTICES, reconcile


COMMIT = """
mutation($input: CreateCommitOnBranchInput!) {
  createCommitOnBranch(input: $input) { commit { oid } }
}
"""


def api(endpoint, payload=None):
    command = ["gh", "api", endpoint]
    body = None
    if payload is not None:
        command.extend(["--method", "POST", "--input", "-"])
        body = json.dumps(payload).encode()
    return json.loads(subprocess.check_output(command, input=body))


def read_file(repo, sha, name):
    item = api(f"repos/{repo}/contents/{name}?ref={sha}")
    if item["type"] != "file" or item["encoding"] != "base64":
        raise ValueError(f"无法读取 {name}")
    return base64.b64decode(item["content"])


def commit(repo, branch, sha, updated):
    change = {
        "branch": {"repositoryNameWithOwner": repo, "branchName": branch},
        "expectedHeadOid": sha,
        "message": {"headline": "chore: 同步第三方依赖声明 [dependabot skip]"},
        "fileChanges": {"additions": [{
            "path": NOTICES.name,
            "contents": base64.b64encode(updated.encode()).decode(),
        }]},
    }
    response = api("graphql", {"query": COMMIT, "variables": {"input": change}})
    if response.get("errors"):
        raise RuntimeError("GitHub 拒绝提交，请核查分支最新 SHA 和写入权限")
    return response["data"]["createCommitOnBranch"]["commit"]["oid"]


def dispatch(repo, branch, sha):
    # GITHUB_TOKEN pushes don't reliably start CI. Request both even if one fails.
    failed = []
    for workflow in ("ci.yml", "integration.yml"):
        result = subprocess.run(["gh", "workflow", "run", workflow, "--repo", repo,
                                 "--ref", branch, "-f", f"expected_sha={sha}"])
        if result.returncode:
            failed.append(workflow)
    if failed:
        raise RuntimeError(f"已提交 {sha}，请在对应 PR 分支手动运行 {', '.join(failed)}")


def sync(repo, run):
    branch, sha = run["head_branch"], run["head_sha"]
    if (run["event"] != "pull_request" or run["actor"]["login"] != "dependabot[bot]"
            or run["head_repository"]["full_name"] != repo
            or not branch.startswith("dependabot/go_modules/")
            or not re.fullmatch("[0-9a-f]{40}", sha)):
        return

    query = urlencode({"state": "open", "base": "main", "head": f"{repo.split('/')[0]}:{branch}"})
    pulls = api(f"repos/{repo}/pulls?{query}")
    if len(pulls) != 1:
        print("未找到唯一的开放 PR，跳过")
        return
    pr = pulls[0]
    if (pr["user"]["login"] != "dependabot[bot]" or pr["state"] != "open"
            or pr["base"]["repo"]["full_name"] != repo or pr["base"]["ref"] != "main"
            or pr["head"]["repo"]["full_name"] != repo or pr["head"]["ref"] != branch
            or pr["head"]["sha"] != sha):
        print("PR 来源或提交已变化，跳过")
        return

    files = api(f"repos/{repo}/pulls/{pr['number']}/files")
    paths = {item["filename"] for item in files}
    if ("go.mod" not in paths or not paths <= {"go.mod", "go.sum", NOTICES.name}
            or any(item["status"] != "modified" for item in files)):
        raise ValueError("PR 包含常规 Go 依赖升级以外的变更，请人工复核")

    # Only read the two pinned data files. No checkout, imports or builds from the PR.
    original = read_file(repo, sha, NOTICES.name).decode()
    with tempfile.TemporaryDirectory() as directory:
        Path(directory, "go.mod").write_bytes(read_file(repo, sha, "go.mod"))
        updated, _ = reconcile(directory, original, update=True)
    if updated == original:
        print("声明已与 go.mod 一致，无需提交或重跑")
        return
    new_sha = commit(repo, branch, sha, updated)
    print(f"已更新 PR #{pr['number']} 的 {NOTICES.name}，提交 {new_sha}", flush=True)
    dispatch(repo, branch, new_sha)


if __name__ == "__main__":
    try:
        event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_bytes())
        sync(os.environ["GITHUB_REPOSITORY"], event["workflow_run"])
    except (OSError, ValueError, RuntimeError, subprocess.CalledProcessError) as exc:
        sys.exit(f"同步失败，{exc}")
