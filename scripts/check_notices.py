"""Compare the versioned module entries in THIRD_PARTY_NOTICES.md with go.mod."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[1]
NOTICES = ROOT / "THIRD_PARTY_NOTICES.md"


def check():
    # Read the manifest without resolving dependencies or modifying module files.
    data = subprocess.check_output(
        ["go", "mod", "edit", "-json", "go.mod"], cwd=ROOT,
        env=dict(os.environ, GOWORK="off", GOTOOLCHAIN="local"),
    )
    manifest = json.loads(data)
    required = {item["Path"]: item["Version"] for item in manifest.get("Require") or []}
    declared = {}
    errors = []
    in_license = False
    for number, line in enumerate(NOTICES.read_text(encoding="utf-8").splitlines(), 1):
        line = line.strip()
        if line.startswith("```"):
            in_license = not in_license
            continue
        if in_license or not line.startswith("- "):
            continue
        match = re.fullmatch(r"- `([^\s`]+)` (v\S+)", line)
        if not match:
            errors.append(f"第 {number} 行格式错误，应为 - `模块路径` v版本号")
            continue
        path, version = match.groups()
        if path in declared:
            errors.append(f"第 {number} 行重复声明 {path}")
        declared[path] = version

    for path, version in sorted(required.items()):
        if path not in declared:
            errors.append(f"缺少声明 - `{path}` {version}")
        elif declared[path] != version:
            errors.append(f"{path} 声明为 {declared[path]}，go.mod 要求 {version}")
    for path in sorted(declared.keys() - required.keys()):
        errors.append(f"多余声明 {path} {declared[path]}，go.mod 未要求此模块")

    if errors:
        sys.exit(f"{NOTICES.name} 与 go.mod 不一致\n" + "\n".join(errors)
                 + "\n请复核上游许可证和 NOTICE，更新对应声明后重新运行 python3 -B scripts/check_notices.py")
    print(f"{NOTICES.name} 与 go.mod 一致，共 {len(required)} 个模块")


if __name__ == "__main__":
    try:
        check()
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        sys.exit(f"无法核对 go.mod 与 {NOTICES.name}，{exc}")
