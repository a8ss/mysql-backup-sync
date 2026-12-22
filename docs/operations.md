# 本地镜像排障与常见问题

先核对使用的二进制、配置和工作目录，再检查本轮日志与已保存的位点。以下使用合成路径和时间，运行前替换为同一个本地镜像的实际值。诊断时不要执行 `setup`、`init` 或 `sync` 试探结果。不要修改状态文件、清空目录或强制跳过事务。

## 第一轮只读检查

```sh
BIN=/opt/example/mysql-backup-sync
CFG=/srv/example/config.yaml
WORK=/srv/example/work
"$BIN" --version
"$BIN" status --config "$CFG"
"$BIN" status --config "$CFG" --json
```

查询退出 0 只说明状态可读。看 `phase`、`position`、`pending`、`last.outcome` 及两类成功时间。若显示源身份不符、状态损坏或目录发生变化，先停止写入并确认配置归属。只读查询发现持锁时等当前任务结束再查。

人读状态的日志路径指向最近记录的命令。预检和持锁跳过可能另有日志，以当次终端显示的日志为准。可在本机按如下方式只列出已知的故障类别。示例文件名需替换为对应的一次运行。

```sh
LOG="$WORK/logs/20260101T120000Z-sync-0123456789ab.jsonl"
python3 - "$LOG" <<'PY'
import json, sys
labels = ("DescribeBackups", "DescribeBinlogs", "下载链接", "无用户库", "空的本地镜像",
          "已有任务持锁", "日志缺口", "提交范围无法核实", "空间不足", "注册定时任务",
          "Bark 已受理", "Bark 推送失败", "运行失败")
with open(sys.argv[1], encoding="utf-8") as stream:
    for line in stream:
        event = json.loads(line)
        text = " ".join(str(event.get(k, "")) for k in ("msg", "error", "stage"))
        for name in labels:
            if name in text:
                print(name)
PY
```

分类输出为空时，核对运行编号，在获授权的本机查看原始错误。不要公开原日志、配置、完整 UUID、GTID 集、SQL、备份、下载链接、设备密钥或主机路径。共享信息时只提供必要的版本、阶段、错误类别、脱敏位点及经过复核的汇总。

## 按现象处理

| 现象 | 首个只读检查 | 判断依据与下一步 | 何时停止 |
| --- | --- | --- | --- |
| 预检取链失败 | 查看上面对应 doctor 日志的分类 | 区分列表请求失败、没有匹配的全量和下载链接失效。维护者在已授权控制台核对地域、源、备份 ID、恢复模式和权限。临时错误消除后再预检同一 ID | 未确认授权、备份加密、身份或校验冲突时不初始化 |
| 逻辑目标不为空 | `"$BIN" status --config "$CFG"`，再做下方只读计数 | 未初始化而目标已有用户库时，另备专用空实例。若这正是已恢复的快照，先核实来源和备份位点，再评估接管 | 无法证明快照对应关系时禁止接管或覆盖 |
| 物理全量已复制 | `"$BIN" status --config "$CFG" --json` | `awaiting_target` 或 `init waiting` 表示等 DBA 启动同一数据目录并准备账号，之后按[物理复验说明](../README.md#全量恢复中断)完成初始化 | `interrupted`、目录或目标身份不同，停止并保留现场 |
| 当前没有新归档 | `"$BIN" status --config "$CFG"` | 最近同步成功更新、位点未变且无待确认，通常可以等下一轮。对照下方时间线和云端已发布列表 | 确认缺少中间序号或出现连续性错误时停止等待并排查 |
| 任务持锁 | `lsof "$WORK/run.lock"` | 有持有进程时等它结束。跳过可能退出 0，查看本轮日志是否出现“已有任务持锁”。文件存在本身不能证明仍在运行 | 进程身份或提交情况未知时勿移除锁、强杀或并发重试 |
| 日志缺口 | 核对本轮日志中的“日志缺口”和 `status --json` 的 `position.next` | 例如需要 000004，却已看到同系列 000005 且本地也缺 000004。请 DBA 核实保留窗口、源切换及能否补齐同源可信归档 | 未补齐时禁止跳号。确认无法补齐则[另建镜像](../README.md#全量恢复中断) |
| 待确认回放 | `"$BIN" status --config "$CFG" --json` | `pending.start` 到 `pending.end` 是未确认范围。保留批次和缓存。经授权恢复正常同步时，由程序先检查目标已执行的 GTID | 出现“提交范围无法核实”、归档不连续、目标身份变化或复验失败时暂停调度，禁止自行重送 |
| 空间不足 | `df -h "$WORK"`，另查目标数据盘与解包盘 | 查看 `storage.categories` 和下方预览。核对解包、导入或复制所需峰值，优先扩容 | 盘点不完整、摘要不符或空间余量未知时不得依赖估算继续恢复 |
| 每小时任务未运行 | 按下节计算任务名，读取对应用户调度状态 | 比对任务参数、二进制路径、配置及最近运行时间。若为注册失败但镜像已初始化，修复用户环境后可重新运行向导并明确选择启用，它会先同步 | 归属、位点或是否已有重复调度不明时，先停下核实 |
| Bark 未实收 | 查看当轮日志的 Bark 分类 | “Bark 已受理”只说明服务接受请求。核对设备通知设置、分组和服务投递记录。“Bark 推送失败”先核对服务地址及本机密钥文件权限。成功、持锁跳过或没有新增归档通常不会通知 | 没有设备端记录就标未核实。勿公开密钥或为试推故意中断真实任务 |

以下只读计数仅用于已授权的专用回环目标。先确认端口和本地选项文件，不能指向源库。

```sh
mysql --defaults-file=/srv/example/mysql.cnf --protocol=TCP --host=127.0.0.1 \
  --port=3307 --user=backup_sync --batch --skip-column-names \
  --execute="SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name NOT IN ('mysql','sys','performance_schema','information_schema')"
```

### 三个时间如何读

示例以 UTC 为准。源事务结束事件的时间是 11:58:30，11:59:00 首次回放成功并确认位点。12:00:00 再次轮询成功，没有新归档。此时查询可能看到以下三行。

```text
最近同步成功 2026-01-01T12:00:00Z
最近位点推进 2026-01-01T11:59:00Z
已回放源事件 2026-01-01T11:58:30Z（距今 90 秒）
```

90 秒是距已确认源事件的时间。写入很少或下一文件仍待归档时，这个数会继续增大。没有可靠时间戳时显示未知，未来时间应核对两端时钟。是否存在日志缺口取决于归档序列，不能只凭时间长短判断。

### 只预览磁盘空间

```sh
"$BIN" cleanup --config "$CFG" --dry-run --keep-last 1
```

若候选分别为 10、20、30 字节，另有一个受保护的当前文件，则输出含“共 2 个归档，预计回收 30 字节”。当前文件及最近一个候选保留。预览不删除文件，逻辑字节也不能保证实际释放量。参见[保留规则](../README.md#只读清理预览)。

### 定位系统任务

在运行同步的用户会话中操作。以下按[调度实现](../schedule.go)对工作目录真实绝对路径求 SHA256，取前 8 字节的十六进制表示。先确认 `WORK` 是配置里的现有目录。

```sh
TASK=$(python3 - "$WORK" <<'PY'
import hashlib, os, sys
path = os.path.realpath(sys.argv[1])
if not os.path.isdir(path):
    sys.exit("请核对工作目录")
print("mysql-backup-sync-" + hashlib.sha256(os.fsencode(path)).hexdigest()[:16])
PY
)
```

macOS 在当前登录用户下核对 LaunchAgent 的 `ProgramArguments`、`StartCalendarInterval` 和上次退出状态。预期为整点运行，参数包含 `sync --config` 和正确的绝对路径。

```sh
LABEL="io.mysql-backup-sync.$TASK"
plutil -p "$HOME/Library/LaunchAgents/$LABEL.plist"
launchctl print "gui/$(id -u)/$LABEL"
```

Linux 读取用户级 timer 与 service，核对 `OnCalendar=hourly`、下一次触发时间和 `ExecStart`。单次服务正常结束后可能不再显示运行中。

```sh
systemctl --user list-timers --all "$TASK.timer"
systemctl --user cat "$TASK.timer" "$TASK.service"
systemctl --user status "$TASK.timer" "$TASK.service"
```

调度器输出可能带私有路径和环境信息，仅在本机核对。任务文件存在但未加载时，检查用户登录会话及注册失败日志。修复后再次启用同一工作目录应复用原任务。

## 常见问题

**能实时同步吗？** 每小时查询归档，不能直接观测源端最新提交，也不会主动切分日志。

**能向本地镜像写测试数据吗？** 仅同步工具写镜像。开发写入请使用独立开发库。

**何时恢复全量，何时接管？** 空目标选择获准的云端全量或同源的本地备份。只有已经独立恢复且能证明快照与位点一致时才接管。见[三条路径](architecture.md#如何确定增量起点)。

**为什么物理恢复要再执行一次初始化？** 复制结束后尚未核对目标 MySQL。需先启动同一数据目录，再复验目录、身份、GTID 和起始位点。

**重复执行会重复写入吗？** 已确认的位点不会从头回放。已提交但未落盘的批次必须先核实，无法证明时会停止。初始化过的镜像会检查身份，不能靠切换备份 ID 覆盖。

**哪些情况必须重建？** 残缺全量、无法补齐的日志缺口、无法核实的提交范围或归属不明且无法恢复可信状态时，保留现场并按[重建步骤](../README.md#全量恢复中断)准备独立替代镜像。
