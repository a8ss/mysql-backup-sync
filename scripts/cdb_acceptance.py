"""Issue 18 验收。check 仅离线检查，full 和 replay 需要 --live。"""
import argparse
from datetime import datetime, timezone
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time

try:
    import yaml
except ImportError:
    sys.exit("缺少 PyYAML，请在验收用的 Python 环境中安装 PyYAML 6.x")

PROGRAM = "mysql-backup-sync"
VERSION = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+")
STAGES = {
    "new": "未开始",
    "checked": "仅离线检查，真实 CDB 未验证",
    "copied": "物理复制完成，未复验",
    "baseline": "已核对基线 A，增量未验证",
    "waiting": "等待归档覆盖 B",
    "repeat": "已核对 B，待无新归档复跑",
    "verified": "已核对 A、B 和无新归档复跑",
}


class Stop(Exception):
    """Only fixed messages and validated, non-private fields can be shown."""


def require(ok, message):
    if not ok:
        raise Stop(message)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def file_sha(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def private_file(path):
    title = path.name if path.name in ("config.yaml", "plan.json", "source-A.tsv", "source-B.tsv",
                                      "boundary.json") else "私有文件"
    require(path.is_file() and not path.is_symlink() and not path.stat().st_mode & 0o077
            and 0 < path.stat().st_size <= 1024 * 1024, f"{title} 须为非空私有普通文件（0600）")
    return path.read_bytes()


def private_dir(path):
    require(path.is_dir() and not path.is_symlink() and not path.stat().st_mode & 0o077,
            "请使用 0700 的独立私有目录")


def atomic_write(path, data):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
        tmp.write(data)
        tmp.flush()
        os.fsync(tmp.fileno())
    os.replace(tmp.name, path)


def encode(obj):
    return (json.dumps(obj, ensure_ascii=False, indent=2) + "\n").encode()


def series(version):
    return tuple(map(int, version.split(".")[:2]))


def candidate(dist, binary):
    arch = {"x86_64": "amd64", "arm64": "arm64", "aarch64": "arm64"}.get(platform.machine())
    system = platform.system().lower()
    require(arch and system in ("linux", "darwin"), "当前系统或架构没有候选包")
    suffix = f"{system}_{arch}"
    packages = list(dist.glob(f"{PROGRAM}_*_{suffix}.tar.gz"))
    require(len(packages) == 1, "当前平台须有唯一候选包")
    package = packages[0]
    require(re.fullmatch(r"mysql-backup-sync_[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9a-zA-Z]+)*_"
                         + suffix + r"\.tar\.gz", package.name), "候选包名称不符")
    build = (dist / "build-info.txt").read_text()
    commit = re.fullmatch(r"commit ([a-f0-9]{40})", build.splitlines()[0])
    require(commit, "构建提交无效")
    digest = file_sha(package)
    lines = (dist / "SHA256SUMS").read_text().splitlines()
    require([s.split() for s in lines if s.endswith(" " + package.name)] == [[digest, package.name]],
            "候选包 SHA256 清单不匹配")
    require(binary.is_file() and not binary.is_symlink() and os.access(binary, os.X_OK),
            "请解包本机候选程序并核对执行权限")
    with tarfile.open(package, "r:gz") as tar:
        members = [m for m in tar if m.name == PROGRAM]
        require(len(members) == 1 and members[0].isfile()
                and members[0].size == binary.stat().st_size
                and sha(tar.extractfile(members[0]).read()) == file_sha(binary),
                "待执行程序与候选包不一致")
    return {"提交": commit[1], "包名": package.name, "SHA256": digest,
            "候选来源": "临时副本演练" if "Local rehearsal only" in build else "候选构建",
            "平台": suffix}


UUID = re.compile(r"[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}")


def position(pos):
    match = re.fullmatch(r"([A-Za-z0-9_.-]+\.)([0-9]{1,19})", pos["file"])
    offset = pos["offset"]
    require(match and int(match[2]) > 0 and type(offset) is int and 4 <= offset < 2**64, "位点格式无效")
    return match[1], int(match[2]), offset


def location(pos):
    family, _, offset = position(pos)
    label = f"日志-{sha(family.encode())[:8]}.{pos['file'].split('.')[-1]}:{offset}"
    if pos.get("next"):
        label += " → " + location({"file": pos["next"], "offset": 4})
    return label


def verify_download(index, rec):
    data = index.with_suffix("")
    require(data.is_file() and not data.is_symlink() and rec["bytes"] == rec["size"] == data.stat().st_size
            and file_sha(data) == rec["sha256"], "下载文件大小或 SHA256 不符")
    return rec["sha256"]


class Acceptance:
    def __init__(self, args, out):
        self.args, self.out, self.root = args, out, args.run_dir
        self.binary = self.root / PROGRAM
        self.config = self.root / "config.yaml"
        self.report = {"format_version": 1, "stage": "new", "environment": {}, "facts": {}, "events": []}
        self.checkpoint = {}
        progress = out / "checkpoint.json"
        evidence = out / "evidence.json"
        if progress.exists() or evidence.exists():
            self.checkpoint = json.loads(private_file(progress))
            data = private_file(evidence)
            require(self.checkpoint["evidence"] == sha(data), "验收记录不一致，请保留现场")
            self.report = json.loads(data)
            require(self.report.get("stage") in STAGES, "验收文件不可用")

    def record(self, step, actual, code=None):
        self.report["events"].append({
            "time": datetime.now(timezone.utc).isoformat(timespec="seconds"),
            "step": step, "actual": actual, "exit": code,
        })

    def save(self, code, result):
        self.record(self.args.phase, result, code)
        stage = self.report["stage"]
        self.report.update(exit=code, result=result, bark="未验证，未发送")
        source = self.report["environment"].get("候选来源", "来源待确认")
        title = "演练报告，不能用作真实验收" if "演练" in source else "CDB 验收报告"
        lines = ["# Issue 18 · " + title, "", f"本轮结果为 **{result}**（退出码 {code}）",
                 "", f"最后确认阶段为 {STAGES[stage]}。Bark 未验证，未发送。",
                 "", "## 候选与环境", ""]
        for name, value in self.report["environment"].items():
            lines.append(f"- {name}  `{value}`")
        lines.extend(["", "## 通过标准", "",
                      "全量与 A 的结构、行数、主键值须一致。连续回放须覆盖 B 的 DML 和 DDL，"
                      "三项主键检查与结构差异均为零。适用时 GTID_SUBSET 应为 1。"
                      "无新归档复跑须退出 0 且数据、位点不变。等待、持锁跳过均不通过。",
                      "", "## 命令与脱敏证据", "", "| UTC | 检查或命令 | 实际结果 | 退出码 |",
                      "| --- | --- | --- | --- |"])
        for row in self.report["events"]:
            rc = row["exit"] if row["exit"] is not None else "—"
            lines.append(f'| {row["time"]} | {row["step"]} | {row["actual"]} | {rc} |')
        lines.extend(["", "## 维护者复核", "",
                      "- [ ] 确认授权范围、操作人、候选来源与前置检查，附受控证据编号。",
                      "- [ ] 核对源端 A、B 边界及冻结窗口，确认真实全量、连续回放与复跑。",
                      "- [ ] 单列 Bark 实收结果、失败项、未验证组合及复核意见。演练不能替代实测。",
                      "", "仅覆盖所列组合。报告不会自动关闭 Issue 18。", ""])
        data = encode(self.report)
        self.checkpoint["evidence"] = sha(data)
        atomic_write(self.out / "evidence.json", data)
        atomic_write(self.out / "checkpoint.json", encode(self.checkpoint))
        atomic_write(self.out / "report.md", "\n".join(lines).encode())

    def material(self, name):
        data = private_file(self.root / name)
        self.inputs[name] = sha(data)
        if not name.endswith(".json"):
            try:
                return data.decode().splitlines()
            except UnicodeDecodeError:
                raise Stop(f"{name} 不是 UTF-8 文件") from None
        try:
            value = json.loads(data)
        except ValueError:
            raise Stop(f"{name} 不是有效 JSON") from None
        require(isinstance(value, dict), f"{name} 须为对象")
        return value

    def check(self):
        self.inputs = {}
        env = candidate(self.args.dist, self.binary)
        self.candidate_info = env.copy()
        self.config_bytes = private_file(self.config)
        self.cfg = yaml.safe_load(self.config_bytes)
        require(isinstance(self.cfg, dict) and isinstance(self.cfg.get("tools", {}), dict)
                and isinstance(self.cfg.get("restore", {}), dict), "请检查 YAML 配置结构")
        source, target = self.cfg["source"], self.cfg["target"]
        require(self.cfg["version"] == 1 and source["provider"] == "tencent-cdb"
                and re.fullmatch(r"cdb-[a-zA-Z0-9_.-]+", source["instance_id"])
                and re.fullmatch(r"[a-zA-Z0-9_.-]+", source["region"]), "CDB 配置不完整")
        require(not self.cfg.get("notifications"), "主验收配置必须关闭 Bark")
        require(isinstance(target["host"], str) and ipaddress.ip_address(target["host"]).is_loopback
                and 0 < target["port"] <= 65535 and target["user"], "目标必须为本地回环地址")
        cloud = Path(source["credentials_file"])
        defaults = Path(target["mysql_defaults_file"])
        require(cloud.is_absolute() and defaults.is_absolute(), "凭据路径必须为绝对路径")
        credentials = yaml.safe_load(private_file(cloud))
        require(isinstance(credentials, dict) and all(
            isinstance(credentials.get(k), str) and credentials[k].strip()
            and not credentials[k].startswith("REPLACE_WITH_") for k in ("secret_id", "secret_key")
        ), "腾讯云凭据缺失或仍为示例值")
        options = private_file(defaults)
        require(b"REPLACE_WITH_MYSQL_PASSWORD" not in options and b"[client]" in options
                and re.search(rb"(?m)^[ \t]*password[ \t]*=[ \t]*\S", options),
                "目标凭据缺失或仍为示例值")
        require(source["instance_id"] != "cdb-example", "请替换示例实例")
        self.work = Path(self.cfg["work_dir"])
        require(self.work.is_absolute() and self.work.resolve() != self.root.resolve(),
                "请使用独立的绝对工作路径")
        private_dir(self.work)
        if "state" not in self.checkpoint:
            require(all(p.name == "logs" and not p.is_symlink() and p.is_dir()
                        and all("-doctor-" in name.name for name in p.iterdir())
                        for p in self.work.iterdir()), "首次验收需要独立空工作目录")
        self.physical = self.cfg.get("restore", {}).get("datadir")
        env["恢复路径"] = "physical" if self.physical else "logical"
        free = shutil.disk_usage(self.work).free
        require(free > 0, "工作盘无可用空间")
        self.tools = {}
        names = ["mysql", "mysqlbinlog"]
        if self.physical:
            require(platform.system() == "Linux", "物理恢复需要 Linux")
            path = Path(self.physical)
            require(path.is_absolute() and path.resolve() == path and path.is_dir(),
                    "物理目标需要真实的专用数据目录")
            if "state" not in self.checkpoint:
                require(not any(path.iterdir()) and os.access(path, os.W_OK),
                        "物理目标需要专用可写空目录")
            names.extend(["xtrabackup", "xbstream", "qpress"])
        for name in names:
            configured = self.cfg.get("tools", {}).get(name)
            tool = configured or shutil.which(name)
            require(tool and Path(tool).is_absolute(), f"找不到 {name}")
            self.tools[name] = tool
            flag = "--help" if name in ("xbstream", "qpress") else "--version"
            probe = subprocess.run([tool, flag], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                   stderr=subprocess.STDOUT, timeout=10)
            text = probe.stdout.decode(errors="replace").lower()
            version = VERSION.search(text)
            require(name in text and "mariadb" not in text and (flag == "--help" or not probe.returncode)
                    and (name == "qpress" or version and series(version[0]) >= (8, 0)),
                    f"{name} 缺失或版本不兼容")
            env[name] = version[0] if version else "已探测，版本待核对"
        require(series(env["mysql"]) == series(env["mysqlbinlog"]), "MySQL 客户端系列不匹配")
        if self.physical:
            require(series(env["xtrabackup"]) == series(env["xbstream"]), "物理恢复工具系列不匹配")
        old = self.report["environment"]
        if "state" in self.checkpoint:
            require(all(old.get(k) == v for k, v in env.items()), "候选或工具版本已变更")
        old.update(env)
        self.record("离线检查", f"包、配置、凭据权限和工具已核对，工作盘可用 {free} 字节。峰值空间需人工确认")

    def mysql(self, step, sql):
        target = self.cfg["target"]
        command = [self.tools["mysql"], "--defaults-file=" + target["mysql_defaults_file"],
                   "--protocol=TCP", "--host=" + target["host"], "--port=" + str(target["port"]),
                   "--user=" + target["user"], "--batch", "--skip-column-names", "--skip-force",
                   "--skip-reconnect", "--local-infile=0", "--connect-timeout=5"]
        env = dict(os.environ, MYSQL_PWD="", MYSQL_TEST_LOGIN_FILE=str(self.work / ".mysql-login-unused"))
        result = subprocess.run(command, input=sql.encode(), capture_output=True, env=env, timeout=30)
        self.record("mysql " + step, "已查询" if not result.returncode else "查询失败", result.returncode)
        require(not result.returncode, "目标查询失败，请检查回环连接、账户和权限")
        return result.stdout.decode().splitlines()

    def cli(self, command):
        # Child output can include paths, signed URLs, SQL and other private diagnostics.
        require(private_file(self.config) == self.config_bytes, "执行期间配置已变更")
        if command in ("doctor", "init", "sync"):
            require(candidate(self.args.dist, self.binary) == self.candidate_info, "执行期间候选已变更")
            require(all(sha(private_file(self.root / name)) == expected
                        for name, expected in self.inputs.items()), "执行期间验收材料已变更")
        args = [self.binary, command, "--config", self.config]
        if command in ("doctor", "init"):
            args.extend(["--backup-id", str(self.plan["backup_id"])])
        proc = subprocess.run(args, capture_output=True,
                              stdin=subprocess.DEVNULL, timeout=self.args.timeout)
        text = proc.stdout.decode(errors="replace")
        skipped = "已有任务持锁" in text
        log = None
        ref = "已运行"
        if command != "status":
            match = re.search(r"^日志 (.+)$", text, re.M)
            if match:
                path = Path(match[1])
                token = re.fullmatch(r"[0-9]{8}T[0-9]{6}Z-" + command + r"-([0-9a-f]{12})\.jsonl", path.name)
                if token and path.parent == self.work / "logs" and not path.is_symlink():
                    log, ref = path, "日志编号 " + token[1]
        self.record(command + " --config <私有配置>", ref, proc.returncode)
        if proc.returncode:
            error = proc.stderr.decode(errors="replace")
            for label in ("日志缺口", "待确认回放", "提交范围无法核实", "空间不足", "全量恢复未完成",
                          "没有匹配恢复模式", "下载链接已失效", "MD5 校验失败", "目标 MySQL"):
                if label in error:
                    raise Stop(f"{command} 失败，涉及{label}，请在本机按日志编号核对")
            raise Stop(f"{command} 失败，请在本机按日志编号核对")
        require(not skipped, "任务持锁跳过，本轮无有效证据")
        if command == "status":
            return text
        require(log, "本轮日志位置无效")
        with log.open() as f:
            events = [json.loads(line) for line in f]
        require(events and all(e["run_id"] == token[1] and e["command"] == command
                               and e["instance"] == self.cfg["source"]["instance_id"] for e in events)
                and events[0]["msg"] == "运行开始" and events[-1]["msg"] == "运行结束",
                "本轮命令与日志证据不一致")
        outcome = events[-1]["result"]
        if command == "doctor":
            require(outcome == "success" and "环境检查通过" in text, "预检未通过")
            for event in events:
                if event["msg"] == "工具路径已核对" and event.get("tool") == "xbstream":
                    require(VERSION.fullmatch(event["version"]), "备份解包工具版本异常")
                    self.report["environment"]["xbstream"] = event["version"]
                    if not self.physical:
                        self.report["environment"]["qpress"] = "预检通过，版本待复核"
            return text
        status = self.cli("status")
        state = self.read_state()
        last = state["last"]
        require(last["command"] == command and last["log"] == str(log) and last["outcome"] == outcome
                and f" {command} {outcome}" in status, "未取得本轮有效状态")
        if outcome == "waiting":
            require(command == "init" and self.physical and state["restoring"]["copied"]
                    and "物理恢复已复制" in status, "非预期的等待状态")
        else:
            p = state["position"]
            require(outcome == "success" and not state.get("restoring")
                    and f"回放位点 {p['file']}:{p['offset']}" in status, "状态与回放位点不符")
        return text, events, state

    def read_state(self):
        state = json.loads((self.work / "state.json").read_bytes())
        source = self.cfg["source"]
        require(state["version"] == 1 and state["source"] == "tencent-cdb/{region}/{instance_id}".format(**source)
                and not state.get("pending"), "源身份异常或存在待确认回放，停止验收")
        return state

    def source(self, name):
        lines = self.material(f"source-{name}.tsv")
        require(len(lines) == 5 and len(lines[0].split("\t")) == 4, f"源端 {name} 快照结构错误")
        version, mode, lower, uuid = lines[0].split("\t")
        version = VERSION.match(version)
        require(version and series(version[0]) >= (8, 0) and mode in ("ON", "OFF")
                and lower in ("0", "1", "2") and UUID.fullmatch(uuid), "源快照元信息不完整")
        rows = ["2", "1\t10", "2\t20"] if name == "A" else ["2", "1\t11\t7", "3\t30\t7"]
        ddl = lines[1].replace("\\n", " ").replace("`", "")
        integer = r"int(?:\([0-9]+\))?\s+not\s+null"
        fields = [r"id\s+" + integer, r"amount\s+" + integer]
        if name == "B":
            fields.append(r"stage\s+" + integer + r"\s+default\s+(?:'7'|7)")
        fields.append(r"primary\s+key\s*\(\s*id\s*\)")
        pattern = r"probe\tCREATE TABLE probe\s*\(\s*" + r"\s*,\s*".join(fields) + r"\s*\)"
        require(re.match(pattern, ddl, re.I) and lines[2:] == rows,
                f"源端 {name} 结构输出或测试行不符合清单")
        info = (version[0], mode, lower, uuid)
        if name == "A":
            self.source_info = info
        else:
            require(info == self.source_info, "源 A、B 实例或环境不同")
        return lines[1:]

    def target(self, expected_uuid=None):
        info = self.mysql("目标身份", """SELECT @@server_uuid, @@datadir, VERSION(), @@GLOBAL.gtid_mode,
            @@GLOBAL.lower_case_table_names, (SELECT COUNT(*) FROM information_schema.schemata
            WHERE schema_name NOT IN ('mysql','information_schema','performance_schema','sys'));""")
        uuid, datadir, version, mode, lower, schemas = info[0].split("\t")
        env = self.report["environment"]
        source, source_mode, source_lower, source_uuid = self.source_info
        version = VERSION.match(version)
        require(UUID.fullmatch(uuid) and uuid.lower() != source_uuid.lower() and
                (uuid == expected_uuid if expected_uuid else schemas == "0"), "目标身份不符或目标非空")
        require(version and series(env["mysql"]) >= series(version[0]) >= series(source)
                and lower == source_lower and (source_mode != "ON" or mode == "ON"),
                "源与目标版本、GTID 或表名大小写设置不符")
        if self.physical:
            require(Path(datadir) == Path(self.physical), "物理恢复目标目录不同")
        env.update({"目标 MySQL": version[0], "目标 GTID": "ON" if mode == "ON" else "非 ON"})
        try:
            space = shutil.disk_usage(datadir).free
            require(space > 0, "目标盘无可用空间")
            env["目标盘可用字节"] = space
        except OSError:
            env["目标盘可用字节"] = "须由 DBA 复核"

    def compare(self, name, expected):
        actual = self.mysql(f"快照 {name}", """SHOW CREATE TABLE cdb_accept18.probe;
            SELECT COUNT(*) FROM cdb_accept18.probe;
            SELECT * FROM cdb_accept18.probe ORDER BY id;""")
        require(actual[:1] == expected[:1], f"{name} 表结构不一致")
        require(actual[1:] == expected[1:], f"{name} 行数或主键值不一致")
        digest = sha(actual[0].encode())
        self.report["facts"][name] = {"schema_sha256": digest, "rows": len(actual) - 2,
                                      "schema_diff": 0, "count_diff": 0, "key_diff": 0}
        checks = "新增、更新、删除及结构" if name == "B" else "结构、主键值"
        self.record(f"快照 {name}", f"{checks}差异均为 0，2 行，结构 SHA256 {digest}")

    def prepare(self):
        self.plan = self.material("plan.json")
        self.a = self.source("A")
        env = self.report["environment"]
        require(type(self.plan.get("backup_id")) is int
                and 0 < self.plan["backup_id"] < 2**63,
                "请在 plan.json 补充获准的 CDB backup_id 正整数")
        kind = self.plan.get("instance_type")
        require(kind in ("高可用版", "集群版", "单节点", "基础版", "三节点", "本地盘", "云盘")
                and self.plan.get("commit") == env["提交"], "实例类型或候选提交不符")
        require(re.fullmatch(r"[a-zA-Z0-9_.-]+", self.plan.get("backup_name", ""))
                and type(self.plan.get("backup_bytes")) is int and 0 < self.plan["backup_bytes"] < 2**63, "全量备份计划无效")
        version, mode, _, _ = self.source_info
        require(series(version) <= series(env["mysql"])
                and (not self.physical or series(env["xtrabackup"]) == series(version)),
                "源版本与工具不匹配")
        env.update({"实例类型": kind, "源 MySQL": version, "源 GTID": mode})
        bind = sha(encode([env["SHA256"], self.plan, self.source_info, self.a, self.cfg, self.tools]))
        require(bind == self.checkpoint.get("binding", bind), "候选、配置或源 A 证据已变更")
        self.binding = bind
        if "state" in self.checkpoint:
            require(self.checkpoint["state"] == file_sha(self.work / "state.json"),
                    "验收外修改了镜像状态，请人工复核")

    def full(self):
        stage = self.report["stage"]
        require(stage in ("new", "checked", "copied"), "已完成全量阶段，禁止重复初始化")
        self.prepare()
        plan = self.plan
        first = stage != "copied"
        if first:
            if not self.physical:
                self.target()
            doctor = self.cli("doctor")
            expected = f"候选全量 {plan['backup_name']} ({self.report['environment']['恢复路径']}, {plan['backup_bytes']} 字节)"
            require(expected in doctor.splitlines() and f"候选备份 ID {plan['backup_id']}" in doctor.splitlines(), "候选全量与获准范围不符")
        else:
            require(self.read_state()["restoring"]["copied"], "物理复制未确认")
        text, events, state = self.cli("init")
        if first:
            files = list((self.work / "downloads").glob("*.full"))
            require(len(files) == 1, "缺少唯一的全量校验记录")
            rec = json.loads(files[0].read_bytes())
            require(rec.get("id") == plan["backup_id"] and (rec["name"], rec["size"], rec["kind"]) ==
                    (plan["backup_name"], plan["backup_bytes"], self.report["environment"]["恢复路径"])
                    and any(e["msg"] == "下载已完成并核对大小" and e["file"] == rec["name"]
                            and e["bytes"] == rec["size"] for e in events), "实际全量与预检不一致")
            digest = verify_download(files[0], rec)
            self.checkpoint["init_downloads"] = [sha(e["file"].encode()) for e in events
                                                 if e["msg"] == "下载已完成并核对大小"]
            md5 = "已核对" if any("校验全量备份大小、云端 MD5" in e["msg"] for e in events) else "未提供"
            self.report["facts"]["backup"] = {"bytes": rec["size"], "sha256": digest,
                                               "cloud_md5": md5, "id_matched": True}
            self.record("全量下载", f"备份 ID 一致，{rec['size']} 字节，云端 MD5 {md5}，SHA256 {digest}")
        if state.get("restoring"):
            self.advance("copied")
            return 3, "物理备份已复制，启动同一目标并准备账号后再运行 full"
        require("已初始化 " in text and not state.get("applied"), "缺少新的全量初始化证据")
        pos = state["position"]
        require(any(e["msg"] == "全量恢复完成" and e["file"] == pos["file"]
                    and e["offset"] == pos["offset"] for e in events), "备份位点与恢复结果不符")
        self.target(state["target_uuid"])
        self.compare("A", self.a)
        family, number, offset = position(pos)
        self.checkpoint["s0"] = [sha(family.encode()), number, offset]
        self.report["facts"].update(S0=location(pos), backup_gtid=bool(state.get("gtid")))
        self.record("基线 A", "S0 " + location(pos) + ("，含 GTID" if state.get("gtid") else "，文件位点"))
        self.advance("baseline")
        return 0, "全量与基线 A 已核对，等待 B，增量未验证"

    def archive_evidence(self, old, new, events):
        start = old["position"]
        if start.get("next"):
            start = {"file": start["next"], "offset": 4}
        end = new["position"]
        family, first, _ = position(start)
        other, last, _ = position(end)
        require(family == other and position(end) > position(start), "回放位点倒退或切换了日志序列")
        if end.get("next"):
            require(position({"file": end["next"], "offset": 4})[:2] == (family, last + 1),
                    "回放末尾的轮转文件不连续")
        count = last - first + 1
        for msg, required in [
            ("开始回放归档", dict(first=start["file"], offset=start["offset"], last=end["file"])),
            ("回放位点已保存", dict(file=end["file"], offset=end["offset"])),
        ]:
            require(any(e["msg"] == msg and e["files"] == count
                        and all(e[k] == v for k, v in required.items()) for e in events),
                    "缺少匹配的连续回放批次日志")
        files = new["applied"][-count:]
        require(len(files) == count, "缺少连续归档证据")
        for number, item in enumerate(files, first):
            name = item["name"]
            raw = name.split("_binlog_", 1)[-1] if name.startswith("cdb") else name
            if raw != name and family == "mysql-bin." and raw.startswith("mysqlbin."):
                raw = "mysql-bin." + raw[len("mysqlbin."):]
            require(position({"file": raw, "offset": 4})[:2] == (family, number)
                    and item["kind"] == "binlog", "已回放归档不连续")
            key = sha(f"binlog/0/{name}/{item['size']}/{item.get('date', '')}".encode())
            index = self.work / "downloads" / (key + ".json")
            rec = json.loads(index.read_bytes())
            require(all(rec[k] == v for k, v in item.items()), "归档索引与回放状态不同")
            digest = verify_download(index, rec)
            require(any(e["msg"] == "下载已完成并核对大小" and e["file"] == name
                        and e["bytes"] == rec["size"] for e in events)
                    or sha(name.encode()) in self.checkpoint["init_downloads"], "缺少归档下载证据")
            self.record(f"归档序号 {number}", f"{rec['size']} 字节，SHA256 {digest}")
        self.report["facts"].setdefault("batches", []).append(
            {"start": location(start), "end": location(end), "files": count})
        self.record("连续回放", f"{location(start)} → {location(end)}，共 {count} 个归档")

    def sync(self, before):
        text, events, after = self.cli("sync")
        require(after["target_uuid"] == before["target_uuid"] and
                after.get("gtid") == before.get("gtid"), "目标或 GTID 模式变化")
        changed = before["position"] != after["position"]
        if "当前没有可接续的新归档" in text:
            require(not changed and before.get("applied") == after.get("applied"),
                    "无新归档时回放位点或已应用清单变化")
        else:
            require("已回放至 " in text and changed, "无有效回放证据")
            self.archive_evidence(before, after, events)
        return after, changed

    def replay_inputs(self):
        b = self.source("B")
        require(b[0] != self.a[0], "B 缺少结构变更")
        boundary = self.material("boundary.json")
        require(isinstance(boundary.get("file"), str)
                and "offset" in boundary and not boundary.get("next"), "boundary.json 缺少有效文件和偏移")
        stop = position(boundary)
        gtids = boundary.get("gtids", "")
        if self.source_info[1] == "ON":
            group = UUID.pattern + r"(?::[1-9][0-9]*(?:-[1-9][0-9]*)?)+"
            require(isinstance(gtids, str) and re.fullmatch(group + "(?:," + group + ")*", gtids),
                    "需要已核实的 B 事务 GTID 集")
            for block in gtids.split(","):
                for interval in block.split(":")[1:]:
                    edges = interval.split("-")
                    require(len(edges[-1]) <= 19 and len(edges[0]) <= 19
                            and int(edges[0]) <= int(edges[-1]) < 2**63, "B 事务 GTID 区间无效")
        else:
            require(gtids == "", "源 GTID 模式与 B 证据不符")
        if "s0" in self.checkpoint:
            start = tuple(self.checkpoint["s0"])
            require(sha(stop[0].encode()) == start[0] and stop[1:] > start[1:], "B 必须位于 S0 之后的同一日志序列")
        else:
            require("state" not in self.checkpoint or self.report["stage"] == "copied",
                    "旧记录缺少 S0，须人工复核")
            self.record("B 材料", "缺少 S0，未核实序列及 B 先后关系")
        fingerprint = sha(encode([b, boundary]))
        require(fingerprint == self.checkpoint.setdefault("boundary", fingerprint), "源 B 或事务边界已变更")
        return b, boundary, stop, gtids

    def replay(self):
        stage = self.report["stage"]
        require(stage in ("baseline", "waiting", "repeat"), "请先核对基线 A，已完成的验收无需重跑")
        self.prepare()
        b, boundary, stop, gtids = self.replay_inputs()
        state = self.read_state()
        self.report["facts"]["source_boundary"] = location(boundary)
        self.record("源 B 提交边界", location(boundary))
        self.target(state["target_uuid"])
        if stage != "repeat":
            state, changed = self.sync(state)
            if position(state["position"]) < stop:
                self.advance("waiting")
                return 3, "待归档，尚未覆盖 B，请在授权窗口内重试 replay"
            require(changed, "尚无覆盖 B 的实际回放证据")
        self.compare("B", b)
        if gtids:
            subset = self.mysql("GTID_SUBSET", f"SELECT GTID_SUBSET('{gtids}', @@GLOBAL.gtid_executed);")
            require(subset == ["1"], "目标未包含 B 的全部源事务 GTID")
            self.record("GTID_SUBSET", "结果为 1，集合 SHA256 " + sha(gtids.encode()))
        else:
            self.record("GTID_SUBSET", "源端 GTID 关闭，按文件位点验收")
        self.report["facts"].update(S1=location(state["position"]), gtid_subset=True if gtids else None)
        self.record("增量终点 S1", location(state["position"]))
        after, changed = self.sync(state)
        self.compare("B", b)
        if changed:
            self.advance("repeat")
            return 3, "复跑期间出现新归档，已核对 B，请在无新归档时重试 replay"
        self.record("无新归档复跑", "结构、数据、位点及轮转信息保持不变，" + location(after["position"]))
        self.report["facts"]["repeat_unchanged"] = True
        self.advance("verified")
        return 0, "全量、增量和复跑自动检查通过，待维护者复核"

    def advance(self, stage):
        self.checkpoint["binding"] = self.binding
        self.checkpoint["state"] = file_sha(self.work / "state.json")
        self.report["stage"] = stage

    def execute(self):
        self.check()
        if self.args.phase == "check":
            if self.args.materials:
                self.prepare()
                if self.args.materials == "replay":
                    self.replay_inputs()
                self.checkpoint["binding"] = self.binding
                self.record("离线材料", self.args.materials + " 材料格式与绑定已核对")
            if self.report["stage"] == "new":
                self.report["stage"] = "checked"
            return 0, "离线检查通过"
        if self.args.phase == "full":
            return self.full()
        for attempt in range(self.args.attempts):
            code, result = self.replay()
            if code != 3 or attempt + 1 == self.args.attempts:
                return code, result
            self.save(code, result)
            time.sleep(self.args.interval)
            self.check()


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("phase", choices=("check", "full", "replay"))
    parser.add_argument("--run-dir", required=True, type=Path, help="清单中的私有 RUN 目录")
    parser.add_argument("--dist", type=Path, default=Path("dist"), help="可信候选包所在目录")
    parser.add_argument("--materials", choices=("full", "replay"), help="check 额外检查指定阶段材料")
    parser.add_argument("--live", action="store_true", help="已获授权，允许真实取链、下载和写入隔离目标")
    parser.add_argument("--timeout", type=int, default=7200, help="单次候选命令的最长秒数")
    parser.add_argument("--attempts", type=int, default=1, help="replay 最多执行的轮数，默认 1")
    parser.add_argument("--interval", type=int, default=300, help="待归档时每次间隔秒数，默认 300")
    args = parser.parse_args()
    if min(args.timeout, args.attempts, args.interval) < 1 or args.attempts > 1 and args.phase != "replay":
        parser.error("时间和轮数须为正整数，仅 replay 支持多轮")
    if args.materials and args.phase != "check":
        parser.error("--materials 仅用于 check")
    if args.live != (args.phase != "check"):
        parser.error("check 只做离线检查，full 和 replay 必须显式指定 --live")
    os.umask(0o077)
    args.run_dir = args.run_dir.absolute()
    try:
        private_dir(args.run_dir)
        out = args.run_dir / "acceptance"
        out.mkdir(exist_ok=True)
        private_dir(out)
        with (out / ".lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            run = Acceptance(args, out)
            try:
                code, result = run.execute()
            except Stop as err:
                code, result = 1, str(err)
            except subprocess.TimeoutExpired:
                code, result = 1, "命令超时，请保留状态并核实恢复或提交结果"
            except KeyboardInterrupt:
                code, result = 130, "已中断，请核实最后一次提交和位点"
            except (OSError, ValueError, KeyError, TypeError, IndexError, AttributeError, yaml.YAMLError,
                    subprocess.SubprocessError, tarfile.TarError):
                code, result = 1, "输入文件、环境或外部命令异常，请在本机核对"
            run.save(code, result)
            print(result, "详见 RUN/acceptance/report.md")
            return code
    except (OSError, ValueError, KeyError, TypeError, AttributeError, Stop):
        print("验收目录不可用、正被占用或上次记录异常，请保留并核对", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
