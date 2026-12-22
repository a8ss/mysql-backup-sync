"""只读复核脱敏材料。不解包、不运行候选程序。"""
import argparse
from datetime import datetime
import hashlib
import json
from pathlib import Path
import re
import sys


class Invalid(Exception):
    pass


def require(ok, category):
    if not ok:
        raise Invalid(category)


def material(path, category):
    require(not path.is_symlink() and path.is_file(), category)
    return path


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as file:
        for chunk in iter(lambda: file.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def verify_build(root, env):
    build = material(root / "build-info.txt", "构建记录").read_text()
    lines = build.splitlines()
    require(lines and re.fullmatch(r"commit [0-9a-f]{40}", lines[0])
            and lines[0][7:] == env.get("提交"), "构建提交")
    platform = env.get("平台")
    require(platform in ("linux_arm64", "linux_amd64", "darwin_arm64", "darwin_amd64"), "平台")
    name = env.get("包名", "")
    require(re.fullmatch(r"mysql-backup-sync_[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9a-zA-Z]+)*_"
                         + platform + r"\.tar\.gz", name), "包名或平台")
    package = material(root / name, "候选包路径")
    require(package.resolve().parent == root.resolve(), "候选包路径")
    checksum = digest(package)
    sums = material(root / "SHA256SUMS", "摘要清单").read_text().splitlines()
    require([s.split() for s in sums if s.split()[-1:] == [name]] == [[checksum, name]]
            and checksum == env.get("SHA256"), "候选包 SHA256 或清单")
    return "Local rehearsal only" in build


POSITION = r"日志-([0-9a-f]{8})\.([0-9]{1,19}):([0-9]{1,20})"


def point(text):
    match = re.fullmatch(POSITION, text)
    require(match and int(match[2]) > 0 and 4 <= int(match[3]) < 2**64, "位点格式")
    return match[1], int(match[2]), int(match[3])


def verify_batches(facts):
    first, stop = point(facts["S0"]), point(facts["source_boundary"])
    require(first[0] == stop[0] and stop > first, "源 B 边界")
    batches = facts["batches"]
    require(isinstance(batches, list) and batches, "缺少批次")
    expected = first
    records = []
    for batch in batches:
        start = point(batch["start"])
        tail, sep, rotation = batch["end"].partition(" → ")
        end = point(tail)
        require(start == expected and end[0] == first[0] and end > start
                and type(batch["files"]) is int and batch["files"] == end[1] - start[1] + 1,
                "回放批次连续性")
        expected = point(rotation) if sep else end
        if sep:
            require(expected == (end[0], end[1] + 1, 4), "轮转目标")
        records.append(f"{batch['start']} → {batch['end']}，共 {batch['files']} 个归档")
    require(facts.get("S1") == batches[-1]["end"] and end >= stop, "S1 未覆盖 B")
    return records


def verify_facts(report):
    facts, env = report["facts"], report["environment"]
    backup = facts["backup"]
    require(backup.get("id_matched") is True and type(backup.get("bytes")) is int
            and backup["bytes"] > 0 and re.fullmatch("[0-9a-f]{64}", backup.get("sha256", "")), "全量匹配")
    for label in ("A", "B"):
        snapshot = facts[label]
        require(re.fullmatch("[0-9a-f]{64}", snapshot.get("schema_sha256", ""))
                and snapshot.get("rows") == 2 and all(type(snapshot.get(k)) is int and snapshot[k] == 0
                for k in ("schema_diff", "key_diff", "count_diff")), label + " 结构或数据差异")
    require(facts["A"]["schema_sha256"] != facts["B"]["schema_sha256"], "B 结构变更")
    require(backup.get("cloud_md5") in ("已核对", "未提供") and type(facts.get("backup_gtid")) is bool,
            "全量校验结论")
    batches = verify_batches(facts)
    mode = env.get("源 GTID")
    require(mode in ("ON", "OFF") and "gtid_subset" in facts
            and facts["gtid_subset"] is (True if mode == "ON" else None)
            and (mode == "OFF" or env.get("目标 GTID") == "ON"), "GTID 证据")
    require(facts.get("repeat_unchanged") is True, "复跑结果")
    events = report["events"]
    require(report["result"] == "全量、增量和复跑自动检查通过，待维护者复核", "回放结果")
    require(events and events[-1]["step"] == "replay" and events[-1]["exit"] == 0
            and events[-1]["actual"] == report["result"], "最后一次回放结果")
    prev = None
    for row in events:
        stamp = datetime.fromisoformat(row["time"].replace("Z", "+00:00"))
        require(stamp.tzinfo and (prev is None or stamp >= prev), "事件时间顺序")
        require(row["exit"] in (None, 0) or row["exit"] == 3 and row["step"] in ("full", "replay"),
                "存在失败事件，需人工复核")
        prev = stamp
    require([e["actual"] for e in events if e["step"] == "连续回放"] == batches, "批次日志顺序")
    # Require an ordered witness, including the second comparison after the no-op sync.
    required = [
        ("doctor --config <私有配置>", ""), ("init --config <私有配置>", ""),
        ("全量下载", f"备份 ID 一致，{backup['bytes']} 字节，云端 MD5 {backup['cloud_md5']}，SHA256 {backup['sha256']}"), ("快照 A", facts["A"]["schema_sha256"]),
        ("基线 A", facts["S0"]), ("源 B 提交边界", facts["source_boundary"]),
        ("sync --config <私有配置>", ""), ("连续回放", batches[-1]),
        ("快照 B", facts["B"]["schema_sha256"]), ("GTID_SUBSET", "结果为 1" if mode == "ON" else "源端 GTID 关闭"),
        ("增量终点 S1", facts["S1"]), ("sync --config <私有配置>", ""),
        ("快照 B", facts["B"]["schema_sha256"]), ("无新归档复跑", facts["S1"]),
    ]
    rows = iter(events)
    for step, evidence in required:
        require(any(e["step"] == step and evidence in e["actual"]
                    and ("--config" not in step or e["exit"] == 0) for e in rows), "缺少证据或事件顺序不符")


def verify(path, dist):
    report = json.loads(material(path, "证据文件").read_bytes())
    local = verify_build(dist, report["environment"])
    if "format_version" not in report:
        return 5, "旧证据仅核实提交、平台、包名与摘要，无法核实完整回放"
    require(type(report["format_version"]) is int and report["format_version"] == 1, "证据格式版本")
    origin = report["environment"].get("候选来源")
    require(origin in ("候选构建", "临时副本演练"), "候选来源")
    if report.get("exit") == 3 and report.get("stage") in ("copied", "waiting", "repeat"):
        return 3, "等待目标启动、归档或复跑，尚未通过"
    require(report.get("exit") == 0, "运行失败或退出码缺失")
    if report.get("stage") in ("new", "checked", "baseline"):
        return 5, "材料尚不完整，无法核实增量"
    require(report.get("stage") == "verified", "验收阶段")
    verify_facts(report)
    if local or origin != "候选构建" or report.get("simulation") or report.get("rehearsal"):
        return 4, "演练材料一致，不能认作真实验收"
    return 0, "候选与验收材料一致，现场真实性须由维护者确认"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("evidence", type=Path)
    parser.add_argument("--dist", required=True, type=Path)
    args = parser.parse_args()
    try:
        code, result = verify(args.evidence, args.dist)
    except Invalid as error:
        code, result = 1, "复核失败，" + str(error)
    except (OSError, ValueError, TypeError, IndexError, KeyError, AttributeError, RecursionError, RuntimeError):
        code, result = 1, "复核失败，材料字段缺失、不可读或格式异常"
    print(result)
    print("Bark 实收未验证，另查维护者记录")
    return code


if __name__ == "__main__":
    sys.exit(main())
