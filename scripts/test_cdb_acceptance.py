"""Black-box tests. No CDB, database, or notification credentials are used."""
import hashlib
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import tarfile
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("cdb_acceptance.py")
REDACTION_MARKER = "private-marker-fake"
COMMIT = "a" * 40
SOURCE = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
TARGET = "abcdabcd-bbbb-cccc-dddd-eeeeeeeeeeee"


class Acceptance(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="private-marker-fake ")
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.dist = self.root / "dist"
        self.dist.mkdir()
        self.work = self.root / "work"
        self.work.mkdir(mode=0o700)
        self.binary = self.root / "mysql-backup-sync"
        self.mysql = self.root / "mysql"
        self.write("mysql", "#!/bin/sh\n[ \"$1\" = --version ] || exit 9\necho 'mysql  Ver 8.0.37 private-marker-fake'\n", 0o700)
        self.write("mysqlbinlog", "#!/bin/sh\necho 'mysqlbinlog  Ver 8.0.37'\n", 0o700)
        self.write("mysql.cnf", "[client]\npassword=private-marker-fake\n")
        self.write("cloud.yaml", 'secret_id: test\nsecret_key: private-marker-fake\n')
        self.cfg = {
            "version": 1,
            "source": {"provider": "tencent-cdb", "region": "ap-test", "instance_id": "cdb-" + REDACTION_MARKER,
                       "credentials_file": str(self.root / "cloud.yaml")},
            "target": {"host": "127.0.0.1", "port": 3307, "user": REDACTION_MARKER,
                       "mysql_defaults_file": str(self.root / "mysql.cnf")},
            "work_dir": str(self.work),
            "tools": {"mysql": str(self.mysql), "mysqlbinlog": str(self.root / "mysqlbinlog")},
        }
        self.write("config.yaml", json.dumps(self.cfg))
        self.pack("#!/bin/sh\necho unexpected > \"$TEST_ROOT/executed\"\nexit 1\n")

    def write(self, name, content, mode=0o600):
        path = self.root / name
        path.write_text(content, encoding="utf-8")
        path.chmod(mode)

    def pack(self, body):
        self.write(self.binary.name, body, 0o700)
        arch = {"arm64": "arm64", "aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
        name = f"mysql-backup-sync_0.0.0-snapshot-aaaaaaa_{platform.system().lower()}_{arch}.tar.gz"
        with tarfile.open(self.dist / name, "w:gz") as tar:
            tar.add(self.binary, arcname=self.binary.name)
        digest = hashlib.sha256((self.dist / name).read_bytes()).hexdigest()
        self.write("dist/SHA256SUMS", f"{digest}  {name}\n")
        self.write("dist/build-info.txt", f"commit {COMMIT}\nLocal rehearsal only. {REDACTION_MARKER}\n")

    def invoke(self, *args, code=0):
        proc = subprocess.run(
            [sys.executable, "-B", SCRIPT, *args, "--run-dir", self.root, "--dist", self.dist],
            env={**os.environ, "TEST_ROOT": str(self.root)}, capture_output=True,
            text=True, timeout=15,
        )
        self.assertEqual(proc.returncode, code, proc.stdout + proc.stderr)
        out = self.root / "acceptance"
        for text in [proc.stdout, proc.stderr, *(p.read_text() for p in out.glob("*") if p.is_file())]:
            for marker in (REDACTION_MARKER, "https://", SOURCE, TARGET, "Traceback"):
                self.assertNotIn(marker, text)
        return proc

    def test_offline_check_and_live_opt_in(self):
        for stage in ("full", "replay"):
            self.invoke(stage, code=2)
        self.invoke("check")
        self.assertFalse((self.root / "executed").exists())
        self.assertFalse(list(self.work.iterdir()))
        out = self.root / "acceptance"
        report = (out / "report.md").read_text()
        for item in ("离线", "未验证", "8.0.37", COMMIT, "演练"):
            self.assertIn(item, report)
        self.assertEqual(json.loads((out / "evidence.json").read_text())["stage"], "checked")
        self.assertEqual((out / "report.md").stat().st_mode & 0o777, 0o600)

    def prepare_full(self):
        self.write("plan.json", json.dumps({"commit": COMMIT, "instance_type": "高可用版",
                                           "backup_id": 7, "backup_name": REDACTION_MARKER + ".sql", "backup_bytes": 4}))
        self.write("source-A.tsv", f"8.0.35\tON\t0\t{SOURCE}\nprobe\tCREATE TABLE probe (id int NOT NULL,amount int NOT NULL,PRIMARY KEY (id))\n2\n1\t10\n2\t20\n")
        self.write("mysql", FAKE, 0o700)
        self.pack(FAKE)

    def test_full_requires_real_restore_and_matches_baseline(self):
        self.prepare_full()
        self.invoke("full", "--live")
        out = (self.root / "acceptance/report.md").read_text()
        self.assertIn("基线 A", out)
        self.assertIn("000001:120", out)
        self.assertIn(hashlib.sha256(b"dump").hexdigest(), out)
        self.assertIn("8.0.35", out)
        self.assertIn("8.0.36", out)
        self.assertIn("高可用版", out)
        self.assertNotIn("CREATE TABLE", out)
        self.invoke("full", "--live", code=1)

    def test_bad_config_or_binary_stops_before_cli(self):
        self.cfg["notifications"] = {"bark": {"server_url": "https://private-marker-fake"}}
        self.write("config.yaml", json.dumps(self.cfg))
        self.invoke("full", "--live", code=1)
        self.assertIn("Bark", (self.root / "acceptance/report.md").read_text())
        self.cfg.pop("notifications")
        self.write("config.yaml", json.dumps(self.cfg))
        self.binary.write_text("#!/bin/sh\nexit 0\n")
        self.invoke("check", code=1)
        self.assertIn("待执行程序", (self.root / "acceptance/report.md").read_text())
        self.assertFalse((self.root / "executed").exists())


    def prepare_replay(self):
        self.prepare_full()
        self.invoke("full", "--live")
        self.write("source-B.tsv", f"8.0.35\tON\t0\t{SOURCE}\nprobe\tCREATE TABLE probe (id int NOT NULL,amount int NOT NULL,stage int NOT NULL DEFAULT '7',PRIMARY KEY (id))\n2\n1\t11\t7\n3\t30\t7\n")
        self.write("boundary.json", json.dumps({"file": REDACTION_MARKER+".000001", "offset": 180,
                                                "gtids": SOURCE + ":1-2"}))

    def test_materials(self):
        self.invoke("check")
        self.invoke("check", "--materials", "full", code=1)
        self.prepare_full()
        raw = json.loads((self.root / "plan.json").read_text())
        for ident in (None, True, -1, 2**63):
            self.write("plan.json", json.dumps(dict(raw, backup_id=ident)))
            self.assertIn("backup_id", self.invoke("check", "--materials", "full", code=1).stdout)
        self.write("plan.json", json.dumps(raw))
        self.invoke("check", "--materials", "full")
        self.write("source-B.tsv", f"8.0.35\tON\t0\t{SOURCE}\nprobe\tCREATE TABLE probe (id int NOT NULL,amount int NOT NULL,stage int NOT NULL DEFAULT '7',PRIMARY KEY (id))\n2\n1\t11\t7\n3\t30\t7\n")
        for gtids in ("", SOURCE+":4-1", SOURCE+":0", SOURCE+":9223372036854775808", SOURCE+":3"):
            self.write("boundary.json", json.dumps(dict(file="log.000001", offset=20, gtids=gtids)))
            self.invoke("check", "--materials", "replay", code=int(gtids != SOURCE+":3"))
        self.assertIn("缺少 S0", (self.root / "acceptance/report.md").read_text())
        self.assertFalse((self.root / "executed").exists())
        self.assertFalse(list(self.work.iterdir()))
        self.write("plan.json", json.dumps(dict(raw, backup_id=8)))
        self.assertIn("变更", self.invoke("full", "--live", code=1).stdout)

    def test_materials_after_baseline(self):
        self.prepare_replay()
        state = (self.work / "state.json").read_bytes()
        raw = (self.root / "source-B.tsv").read_text()
        for invalid in (raw.replace(SOURCE, TARGET), raw.replace("stage", "other"),
                        raw.replace("DEFAULT '7'", "DEFAULT '6'"), raw.replace("30", "31")):
            self.write("source-B.tsv", invalid)
            self.invoke("check", "--materials", "replay", code=1)
        self.write("source-B.tsv", raw)
        for name, offset in (("other.000001", 130), (REDACTION_MARKER+".000001", 120), (REDACTION_MARKER+".000001", 180)):
            self.write("boundary.json", json.dumps(dict(file=name, offset=offset, gtids=SOURCE+":1-2")))
            self.invoke("check", "--materials", "replay", code=int(offset != 180))
        self.assertEqual(state, (self.work / "state.json").read_bytes())
        self.assertEqual(json.loads((self.root / "acceptance/evidence.json").read_bytes())["stage"], "baseline")

    def test_drift_after_doctor(self):
        self.prepare_full()
        self.write("mode", "edit-plan")
        self.assertIn("材料已变更", self.invoke("full", "--live", code=1).stdout)
        self.assertFalse((self.work / "state.json").exists())
        self.assertFalse(list((self.work / "logs").glob("*-init-*")))

    def test_bad_index_id(self):
        self.prepare_full()
        self.write("mode", "wrong-id")
        self.assertIn("实际全量", self.invoke("full", "--live", code=1).stdout)

    def test_wait_then_advance_and_repeat(self):
        self.prepare_replay()
        self.write("mode", "waiting")
        self.invoke("replay", "--live", code=3)
        self.assertIn("待归档", (self.root / "acceptance/report.md").read_text())
        self.write("mode", "")
        self.invoke("replay", "--live")
        evidence = json.loads((self.root / "acceptance/evidence.json").read_bytes())
        self.assertEqual(evidence["stage"], "verified")
        report = (self.root / "acceptance/report.md").read_text()
        for value in ("基线 A", "快照 B", "GTID_SUBSET", "000001:120", "000001:200", "复跑", "未发送"):
            self.assertIn(value, report)

    def test_live_replay_refuses_drift_or_wrong_evidence(self):
        self.prepare_replay()
        self.cfg["target"]["port"] += 1
        self.write("config.yaml", json.dumps(self.cfg))
        self.invoke("replay", "--live", code=1)
        self.assertIn("已变更", (self.root / "acceptance/report.md").read_text())
        self.cfg["target"]["port"] -= 1
        self.write("config.yaml", json.dumps(self.cfg))
        self.write("mode", "gtid-missing")
        self.invoke("replay", "--live", code=1)
        self.assertIn("GTID", (self.root / "acceptance/report.md").read_text())
        self.assertNotIn("verified", (self.root / "acceptance/evidence.json").read_text())

    def test_wait_with_bounded_polling(self):
        self.prepare_replay()
        self.write("mode", "wait-once")
        self.invoke("replay", "--live", "--attempts", "2", "--interval", "1")
        report = (self.root / "acceptance/report.md").read_text()
        self.assertIn("待归档", report)
        self.assertIn("无新归档复跑", report)

    def test_refuse_unapproved_backup(self):
        self.prepare_full()
        self.write("mode", "different-backup")
        self.invoke("full", "--live", code=1)
        self.assertFalse((self.work / "state.json").exists())
        self.assertIn("获准范围", (self.root / "acceptance/report.md").read_text())

    def test_protect_credentials_and_handle_bad_config(self):
        (self.root / "mysql.cnf").chmod(0o644)
        self.invoke("check", code=1)
        self.assertIn("0600", (self.root / "acceptance/report.md").read_text())
        (self.root / "mysql.cnf").chmod(0o600)
        self.cfg["tools"] = ["malformed-private-marker-fake"]
        self.write("config.yaml", json.dumps(self.cfg))
        self.invoke("check", code=1)

    def expect_replay_failure(self, mode, reason):
        self.prepare_replay()
        self.write("mode", mode)
        self.invoke("replay", "--live", code=1)
        data = json.loads((self.root / "acceptance/evidence.json").read_text())
        self.assertIn(reason, data["result"])
        self.assertNotEqual(data["stage"], "verified")

    def test_lock_skip_is_not_success(self):
        self.expect_replay_failure("skip", "持锁")

    def test_log_gap_stops(self):
        self.expect_replay_failure("gap", "日志缺口")

    def test_pending_batch_stops(self):
        self.expect_replay_failure("pending", "待确认")

    def test_repeat_requires_unchanged_position(self):
        self.expect_replay_failure("shift", "位点或已应用")

    def test_changed_rows_fail(self):
        self.expect_replay_failure("wrong-row", "主键值")

    def test_corrupt_archive_fails(self):
        self.expect_replay_failure("corrupt", "SHA256")

    def test_changed_schema_fails(self):
        self.expect_replay_failure("wrong-ddl", "表结构")


    def test_physical_restore_pauses_for_dba(self):
        # Simulate the Linux host at the platform boundary, never start a real mysqld.
        from unittest.mock import patch
        import cdb_acceptance

        with patch.object(platform, "system", return_value="Linux"), \
                patch.dict(os.environ, TEST_ROOT=str(self.root)), \
                patch.object(sys, "argv", [str(SCRIPT), "full", "--live", "--run-dir", str(self.root),
                                          "--dist", str(self.dist)]):
            self.prepare_full()
            data = self.root.resolve() / "mirror"
            data.mkdir()
            self.cfg["restore"] = {"datadir": str(data)}
            for name in ("qpress", "xbstream", "xtrabackup"):
                self.write(name, f"#!/bin/sh\necho '{name} 8.0.37'\n", 0o700)
                self.cfg["tools"][name] = str(self.root / name)
            self.write("config.yaml", json.dumps(self.cfg))
            mask = os.umask(0o077)
            try:
                self.assertEqual(cdb_acceptance.main(), 3)
                self.assertIn("物理备份已复制", (self.root / "acceptance/report.md").read_text())
                self.assertEqual(cdb_acceptance.main(), 0)
                self.assertIn("基线 A", (self.root / "acceptance/report.md").read_text())
            finally:
                os.umask(mask)

    def test_file_position_without_gtid(self):
        self.prepare_full()
        self.write("mode", "no-gtid")
        a = (self.root / "source-A.tsv").read_text().replace("\tON\t", "\tOFF\t")
        self.write("source-A.tsv", a)
        self.invoke("full", "--live")
        self.write("source-B.tsv", f"8.0.35\tOFF\t0\t{SOURCE}\nprobe\tCREATE TABLE probe (id int NOT NULL,amount int NOT NULL,stage int NOT NULL DEFAULT '7',PRIMARY KEY (id))\n2\n1\t11\t7\n3\t30\t7\n")
        self.write("boundary.json", json.dumps({"file": REDACTION_MARKER+".000001", "offset": 180}))
        self.invoke("replay", "--live")
        self.assertIn("按文件位点验收", (self.root / "acceptance/report.md").read_text())

    def test_reject_example_credentials(self):
        self.write("cloud.yaml", 'secret_id: REPLACE_WITH_CAM_SECRET_ID\nsecret_key: REPLACE_WITH_CAM_SECRET_KEY\n')
        self.invoke("check", code=1)
        self.assertIn("凭据", (self.root / "acceptance/report.md").read_text())

    def test_report_rejects_incomplete_state(self):
        self.prepare_replay()
        self.write("work/state.json", '{"pending":{}}')
        self.invoke("replay", "--live", code=1)
        self.assertIn("修改了镜像状态", (self.root / "acceptance/report.md").read_text())

# External commands follow main.go, state.go, cache.go and the DBA TSV contract.
FAKE = r'''#!/usr/bin/env python3
import hashlib, json, os, sys
from pathlib import Path

root = Path(os.environ["TEST_ROOT"])
work = root / "work"
state = work / "state.json"
redaction_marker = "private-marker-fake"
target = "abcdabcd-bbbb-cccc-dddd-eeeeeeeeeeee"
print("https://private-marker-fake?signature=example", file=sys.stderr)
mode = (root / "mode").read_text() if (root / "mode").exists() else ""
if Path(sys.argv[0]).name == "mysql":
    if sys.argv[1] == "--version":
        print("mysql  Ver 8.0.37")
        sys.exit()
    sql = sys.stdin.read()
    assert "--host=127.0.0.1" in sys.argv and "--port=3307" in sys.argv
    if "SHOW CREATE TABLE" in sql:
        if json.loads(state.read_text()).get("applied"):
            if mode == "wrong-ddl":
                print("probe\\tPRIVATE")
            last = "99" if mode == "wrong-row" else "30"
            print(f"probe\tCREATE TABLE probe (id int NOT NULL,amount int NOT NULL,stage int NOT NULL DEFAULT '7',PRIMARY KEY (id))\n2\n1\t11\t7\n3\t{last}\t7")
        else:
            print("probe\tCREATE TABLE probe (id int NOT NULL,amount int NOT NULL,PRIMARY KEY (id))\n2\n1\t10\n2\t20")
    elif "GTID_SUBSET" in sql:
        print(int(mode != "gtid-missing"))
    else:
        data = json.loads((root / "config.yaml").read_text()).get("restore", {}).get("datadir", root)
        print(f"{target}\t{data}\t8.0.36\tON\t0\t{int(state.exists())}")
    sys.exit()

cfg = json.loads((root / "config.yaml").read_text())
cmd = sys.argv[1]
assert sys.argv[2:] == ["--config", str(root / "config.yaml")] + (["--backup-id", "7"] if cmd in ("doctor", "init") else [])
(root / "executed").touch()
if cmd == "status":
    s = json.loads(state.read_text())
    pos = s["position"]
    if s.get("restoring"):
        print("物理恢复已复制，等待启动目标 MySQL 后执行 init 复验")
    else:
        print(f"回放位点 {pos['file']}:{pos['offset']}")
    print("最近运行 2026-12-23T00:00:00Z", s["last"]["command"], s["last"]["outcome"])
    sys.exit()
logs = work / "logs"
logs.mkdir(exist_ok=True)
rid = f"{len(list(logs.iterdir())):012x}"
log = logs / f"20261223T000000Z-{cmd}-{rid}.jsonl"
print("日志", log)
def event(msg, **kw):
    with log.open("a") as f:
        f.write(json.dumps(dict(msg=msg, command=cmd, instance="cdb-"+redaction_marker, run_id=rid, **kw))+"\n")

def artifact(name, payload, kind, ident):
    d = work / "downloads"
    d.mkdir(exist_ok=True)
    key = hashlib.sha256(f"{kind}/{ident}/{name}/{len(payload)}/date".encode()).hexdigest()
    (d / key).write_bytes(payload)
    a = dict(name=name, date="date", size=len(payload), kind=kind, id=ident)
    suffix = ".json" if kind == "binlog" else ".full"
    (d / (key+suffix)).write_text(json.dumps(dict(a, bytes=len(payload), sha256=hashlib.sha256(payload).hexdigest())))
    event("下载已完成并核对大小", file=name, bytes=len(payload))
    return a

kind = "physical" if "restore" in cfg else "logical"
event("运行开始")
if cmd == "doctor":
    if mode == "edit-plan":
        (root / "plan.json").write_text("{}")
    name = "wrong" if mode == "different-backup" else redaction_marker
    print("候选备份 ID 7")
    print(f"候选全量 {name}.sql ({kind}, 4 字节)")
    print("目标 MySQL 8.0.36")
    print("环境检查通过。")
elif cmd == "init":
    event("云端未提供 MD5，记录本地 SHA256，恢复前仍需核对文件格式和位点")
    if not state.exists():
        artifact(redaction_marker+".sql", b"dump", kind, 8 if mode == "wrong-id" else 7)
        if kind == "physical":
            s = dict(version=1, source="tencent-cdb/ap-test/cdb-"+redaction_marker, position={}, restoring=dict(copied=True),
                     last=dict(command=cmd, outcome="waiting", log=str(log)))
            state.write_text(json.dumps(s))
            event("运行结束", result="waiting")
            sys.exit()
    pos = dict(file=redaction_marker+".000001", offset=120)
    event("全量恢复完成", **pos)
    s = dict(version=1, source="tencent-cdb/ap-test/cdb-"+redaction_marker, target_uuid=target, gtid=mode!="no-gtid",
             position=pos, last=dict(command=cmd, outcome="success", log=str(log)))
    state.write_text(json.dumps(s))
    print(f"已初始化 {redaction_marker}.000001:120")
elif cmd == "sync":
    s = json.loads(state.read_text())
    pos = s["position"]
    if mode == "skip":
        print("已有任务持锁，本轮跳过")
        sys.exit()
    if mode == "gap":
        event("运行失败", error=redaction_marker)
        print("日志缺口: " + redaction_marker, file=sys.stderr)
        sys.exit(1)
    if mode == "wait-once":
        (root / "mode").write_text("")
        mode = "waiting"
    if mode != "waiting" and pos["offset"] == 120:
        a = artifact(redaction_marker+".000001", b"archive", "binlog", 0)
        event("开始回放归档", first=pos["file"], offset=120, last=pos["file"], files=1)
        pos.update(offset=200, next=redaction_marker+".000002")
        event("回放位点已保存", file=pos["file"], offset=200, files=1)
        if mode == "corrupt":
            (work / "downloads" / next((work / "downloads").glob("*.json")).stem).write_bytes(b"garbage")
        s["applied"] = [a]
        print(f"已回放至 {redaction_marker}.000001:200")
    else:
        if mode == "shift":
            pos["offset"] = 201
        print(f"当前没有可接续的新归档，位点 {pos['file']}:{pos['offset']}")
    s["last"] = dict(command=cmd, outcome="success", log=str(log))
    if mode == "pending":
        s["pending"] = {"start":{}}
    state.write_text(json.dumps(s))
else:
    sys.exit(2)
event("运行结束", result="success")
'''
