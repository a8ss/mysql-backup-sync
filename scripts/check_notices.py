"""Check module declarations or refresh just their existing version fields."""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[1]
NOTICES = ROOT / "THIRD_PARTY_NOTICES.md"


def reconcile(directory, notices, *, update=False):
    # Read the manifest without resolving dependencies or modifying module files.
    env = {k: os.environ[k] for k in ("PATH", "HOME", "GOROOT", "TMPDIR") if k in os.environ}
    data = subprocess.check_output(
        ["go", "mod", "edit", "-json", "go.mod"], cwd=directory,
        env=dict(env, GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off"),
    )
    manifest = json.loads(data)
    required = {item["Path"]: item["Version"] for item in manifest.get("Require") or []}
    declared = {}
    errors = []
    if update and manifest.get("Replace"):
        errors.append("go.mod 含 replace，请人工复核实际依赖及许可证")
    in_license = False
    lines = notices.splitlines(keepends=True)
    for number, line in enumerate(lines, 1):
        if line.lstrip().startswith("```"):
            in_license = not in_license
            continue
        if in_license or not line.lstrip().startswith("- "):
            continue
        match = re.fullmatch(r"\s*- `([^\s`]+)` (v\S+)\s*", line)
        if not match:
            errors.append(f"第 {number} 行格式错误，应为 - `模块路径` v版本号")
            continue
        path, version = match.groups()
        if path in declared:
            errors.append(f"第 {number} 行重复声明 {path}")
        if update and path in required:
            version = required[path]
            lines[number - 1] = line[:match.start(2)] + version + line[match.end(2):]
        declared[path] = version

    if in_license:
        errors.append("许可证代码块未闭合")
    for path, version in sorted(required.items()):
        if path not in declared:
            errors.append(f"缺少声明 - `{path}` {version}")
        elif declared[path] != version:
            errors.append(f"{path} 声明为 {declared[path]}，go.mod 要求 {version}")
    for path in sorted(declared.keys() - required.keys()):
        errors.append(f"多余声明 {path} {declared[path]}，go.mod 未要求此模块")

    if errors:
        raise ValueError(f"{NOTICES.name} 与 go.mod 不一致\n" + "\n".join(errors)
                         + "\n请复核上游许可证和 NOTICE，更新对应声明后重新运行 python3 -B scripts/check_notices.py")
    return "".join(lines), len(required)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--write", action="store_true", help="只同步已有模块的版本号")
    args = parser.parse_args()
    try:
        original = NOTICES.read_bytes().decode()
        result, count = reconcile(ROOT, original, update=args.write)
        if result != original:
            NOTICES.write_bytes(result.encode())
        print(f"{NOTICES.name} 与 go.mod 一致，共 {count} 个模块")
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        sys.exit(f"无法核对 go.mod 与 {NOTICES.name}，{exc}")
