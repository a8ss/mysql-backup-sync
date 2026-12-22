# Issue 18 · 真实 CDB 验收清单

**通过条件**是用 [同一候选包](../README.md#发布候选包)，从一个获准的真实腾讯云 CDB 完成全量恢复、连续回放和无新归档复跑。数据、结构、位点均须对得上。Bark 投递单列。按顺序勾选，把末尾的脱敏记录交给维护者复核[六项验收记录](#8-异常处理与脱敏记录)。

**执行顺序**　准备测试表 A → 等全量备份完成 → 下载并恢复 A → 源端写入变更 B → 等 binlog 归档 → 回放核对 B → 无新归档复跑。

把源端写入分两次安排。基线 A 必须早于全量备份开始，变更 B 要等目标 A 核对通过后再写。预留备份和归档等待时间，记下日志保留截止时间和验收截止时间。

需要脚本执行时，先完成第 1、2 节的环境与配置准备，再转到[自动化运行](#自动化运行)。第 3、5 节给出了 DBA 使用的测试 SQL。

## 1. 维护者准备环境与授权

- [ ] 选用**已有的隔离测试 CDB**，记录地域、实例类型、版本、GTID 模式、备份计划和归档保留范围。确认整实例数据都允许下载和恢复。只在获准的空测试库 `cdb_accept18` 操作，其他账号不写测试表。没有写授权时，由 DBA 提供已有的 A、B 两个快照、变更清单及对应的真实全量和连续归档，跳过写入步骤。没有同一边界的证据则暂停。
- [ ] 确认**下载通道**可用。验收主机可通过 HTTPS 访问 `cdb.tencentcloudapi.com` 和 API 返回的下载主机，出口符合该地域的下载限制。在控制台「实例管理 → 备份恢复」确认有成功的未加密整实例全量，以及可接续的日志备份。两者均需通过 API 取得 HTTPS `InternetUrl`。只有内网链接、不可下载的快照或已落冷且不可外网下载的备份无法走本流程。见[腾讯云下载限制](https://cloud.tencent.com/document/product/236/80318)。
- [ ] 为**本地镜像**准备与源库和开发库分离的专用空 MySQL，示例为 `127.0.0.1:3307`。排除端口转发到其他实例，核对数据目录、字符集和 `lower_case_table_names`。禁用定时同步、其他写入、事件调度和自动复制，隔离恢复出的账号与外部连接。含 GTID 的备份需要目标 `gtid_mode=ON`。
- [ ] 核对**主机、工具与空间**。首轮建议用同系列 MySQL 8.0，Linux 或 macOS，amd64 或 arm64。准备 Bash、tar、SHA256 校验工具及同系列的 Oracle `mysql` 和 `mysqlbinlog`，客户端系列 ≥ 目标 ≥ 源，均 ≥ 8.0。用 `df -h` 分别核对工作区和目标盘，按全量下载、解包及准备、归档积压、恢复后数据和日志的峰值预留。同盘需合计，未知开销须人工估算。
- [ ] 记录**授权边界**，包括责任人、时间窗、允许的实例与数据范围、证据保管位置和保留期。确认流量费用在已批准范围内。不改生产源库、不创建付费资源、不放宽下载限制。额外的手动备份或强制轮转须单独获准。Bark 测试设备和发送授权单列。

### 按实际备份二选一

| 路径 | 全量与位点要求 | 目标初始状态与工具 |
| --- | --- | --- |
| 逻辑 | SQL、gzip SQL 或 xbstream 解出的一份完整 SQL。SQL 前 8 MiB 内有注释形式的 `CHANGE MASTER TO` 或 `CHANGE REPLICATION SOURCE TO`，带日志文件名和偏移 | MySQL 已启动，无用户库。xbstream 包另备 `xbstream` 和 `qpress`。不配置 `restore.datadir` |
| 物理 | xbstream 包含可信 `xtrabackup_binlog_info` | 仅 Linux。目标已停机，`restore.datadir` 是已存在、非软链接、可写的专用空目录。准备匹配源系列的 `xtrabackup`、`xbstream` 和可用的 `qpress` |

两条路径都需要文件名和偏移。只有 GTID、缺少备份位点或不支持的封装，记录实际格式并暂停。不要手工拼位点。

### 权限分工

| 谁使用 | 要准备的权限 | 如何确认 |
| --- | --- | --- |
| 工具的腾讯云 CAM 身份 | 专用子账号，仅申请 [`cdb:DescribeBackups`](https://cloud.tencent.com/document/api/236/15842) 和 [`cdb:DescribeBinlogs`](https://cloud.tencent.com/document/api/236/15843)，限制已批准的访问范围 | `doctor` 能列出全量、探测下载并查询日志。`init` 和 `sync` 分别验证完整下载。工具无需源库 MySQL 密码 |
| 源库 DBA | 预建专用空库。执行样例者在该库有 `CREATE`、`ALTER`、`SELECT`、`INSERT`、`UPDATE`、`DELETE`。只读验收由 DBA 提供等价证据 | 位点可由有 `REPLICATION CLIENT` 的 DBA 在 [8.0](https://dev.mysql.com/doc/refman/8.0/en/show-master-status.html) 或 [8.4](https://dev.mysql.com/doc/refman/8.4/en/show-binary-log-status.html) 读取，不给工具开源库复制账号 |
| 目标 DBA 和回放账号 | DBA 全局确认空实例，账号可见所有用户库、能查询身份与 GTID，具备实际全量 SQL 和归档涉及的 DDL、DML 权限。执行 `BINLOG` 所需权限按版本评估，如 `REPLICATION_APPLIER` 配合各事件权限或 `BINLOG_ADMIN` | 按实际转储核对 `GTID_PURGED`、`sql_log_bin` 等变量的权限。只在隔离目标配置。见 [BINLOG 权限](https://dev.mysql.com/doc/refman/8.0/en/binlog.html)和[系统变量权限](https://dev.mysql.com/doc/refman/8.0/en/privileges-provided.html) |
| 主机操作人 | 可运行候选包、读私有配置、写工作目录。物理路径另需专用数据目录写权限和 DBA 协助调整属主、启停该目标 | 不要求同步进程以 root 常驻。开发和测试账户只读 |

**请管理员核实 CAM 授权粒度**。腾讯云 [CDB 资源列表](https://cloud.tencent.com/document/product/236/14467)将上述两项列为支持实例级授权，[CAM 接口表](https://cloud.tencent.com/document/product/598/69878)列为操作级。先由管理员按实例和出口限制核实有效策略。遇到拒绝先分清 API 鉴权与下载来源限制，若需扩大范围，暂停并由管理员另行审批。

## 2. 锁定候选包，在仓库外准备配置

- [ ] 核对 [候选包](../README.md#发布候选包)的源提交与通过版本预检、默认测试、回放中断和重建集成测试的提交一致。从可信构建取得整套 `dist/`，记录完整提交、包名、SHA256、系统和架构。标有 `Local rehearsal only` 的包只代表临时副本。换包后不能沿用原包的结论。
- [ ] 在仓库根目录打开新的 Bash，先执行本段。任一校验失败即停。后续用同一会话，保留打印出的私有目录路径以便跨日继续。

```bash
set -eu
umask 077
head -n 4 dist/build-info.txt
(cd dist && if command -v sha256sum >/dev/null; then
  sha256sum -c SHA256SUMS
else
  shasum -a 256 -c SHA256SUMS
fi)
case "$(uname -sm)" in
  "Darwin arm64") platform=darwin_arm64 ;;
  "Darwin x86_64") platform=darwin_amd64 ;;
  "Linux aarch64"|"Linux arm64") platform=linux_arm64 ;;
  "Linux x86_64") platform=linux_amd64 ;;
  *) echo "无匹配候选包"; exit 1 ;;
esac
packages=(dist/mysql-backup-sync_*_"$platform".tar.gz)
[[ ${#packages[@]} == 1 && -f ${packages[0]} ]] || exit 1
grep -F "  ${packages[0]##*/}" dist/SHA256SUMS
RUN=$(mktemp -d "$HOME/cdb18.XXXXXX")
printf 'RUN=%s\n' "$RUN"
tar -xzf "${packages[0]}" -C "$RUN" mysql-backup-sync
"$RUN/mysql-backup-sync" --help
mysql --version
mysqlbinlog --version
mkdir "$RUN/work"
cp examples/config.yaml "$RUN/config.yaml"
cp examples/tencent-cloud.yaml.example "$RUN/tencent-cloud.yaml"
cp examples/mysql.cnf.example "$RUN/mysql.cnf"
chmod 600 "$RUN/config.yaml" "$RUN/tencent-cloud.yaml" "$RUN/mysql.cnf"
set +e
```

- [ ] 在本机私密编辑三份文件。`tencent-cloud.yaml` 填 `secret_id`、`secret_key`，`mysql.cnf` 只放目标 `[client]` 的密码。`config.yaml` 填实际 `region`、`instance_id`，将 `credentials_file`、`mysql_defaults_file` 和 `work_dir` 改为上面对应的**绝对路径**。YAML 不会展开 `$RUN`。仅物理路径填写 `restore.datadir`。主配置保持 Bark 关闭。
- [ ] 使用[自动化运行](#自动化运行)时跳过下面的函数。仅手动流程需要加载它们。跨日重开 Bash 时先恢复 `RUN` 的绝对路径并执行 `umask 077`。目标连接参数若有调整，同步改下方命令。

```bash
BIN="$RUN/mysql-backup-sync"
CFG="$RUN/config.yaml"
run18() {
  local rc=0
  "$BIN" "$@" --config "$CFG" || rc=$?
  printf '%s exit=%d\n' "$1" "$rc"
  return "$rc"
}
target18() {
  MYSQL_PWD= MYSQL_TEST_LOGIN_FILE="$RUN/unused" mysql \
    --defaults-file="$RUN/mysql.cnf" --protocol=TCP --host=127.0.0.1 \
    --port=3307 --user=backup_sync --batch --skip-column-names --skip-force "$@"
}
snapshot18() {
  target18 --execute='SHOW CREATE TABLE cdb_accept18.probe;
    SELECT COUNT(*) FROM cdb_accept18.probe;
    SELECT * FROM cdb_accept18.probe ORDER BY id;'
}
```

## 自动化运行

完成第 1 节和第 2 节的解包、配置后，使用 [`scripts/cdb_acceptance.py`](../scripts/cdb_acceptance.py) 代替第 4 至 6 节的手动命令。**同一个工作目录只选一种流程**。脚本只对本地镜像发起 SQL 查询，实际恢复和回放交给核验过的候选程序。源库写入、备份选择授权、物理目标启停和 Bark 实收仍由人确认。

### 离线检查

使用 Python 3.9+ 和 PyYAML 6.x。可在专用虚拟环境安装 `python3 -m pip install 'PyYAML>=6,<7'`。以下命令都从仓库根目录运行，`RUN` 沿用第 2 节的路径。默认使用 `dist/`，也可传 `--dist /path/to/dist`。`RUN` 和 `work_dir` 权限为 `0700`，输入文件为 `0600`。

```bash
python3 scripts/cdb_acceptance.py check --run-dir "$RUN"
```

`check` 核对平台、构建提交、当前包 SHA256、已解包程序字节、回环地址、凭据权限、工具版本及工作盘空间，只执行本机工具的版本或帮助命令。不会连接 MySQL、CDB 或 Bark。云端权限、目标身份、下载空间下限和真实交付格式要等后续步骤验证，峰值空间仍需 DBA 确认。

### 固定源端证据

由 DBA 按第 3 节准备 A。使用已有授权的源库客户端，分别在 A 和第 5 节的 B 提交后，保存以下查询的批处理输出。在 DBA 的私有目录中执行，`SOURCE_CNF` 指向 DBA 自己的源库连接选项文件。仅把两个 TSV 经获准的渠道放到 `$RUN` 下，源库连接文件留在 DBA 端。

```bash
umask 077
export_cdb18_snapshot() {
  mysql --defaults-file="$SOURCE_CNF" --batch --skip-column-names --skip-force \
    --execute='SELECT VERSION(), @@GLOBAL.gtid_mode, @@GLOBAL.lower_case_table_names, @@server_uuid;
    SHOW CREATE TABLE cdb_accept18.probe;
    SELECT COUNT(*) FROM cdb_accept18.probe;
    SELECT * FROM cdb_accept18.probe ORDER BY id;' > "$1"
}
export_cdb18_snapshot source-A.tsv
# B 提交并冻结后再执行 export_cdb18_snapshot source-B.tsv
```

保留 MySQL 默认的批处理转义和制表符。脚本按第 3、5 节的固定测试行逐项对账，并严格比较 `SHOW CREATE TABLE`。不同版本的 DDL 展示差异也会触发人工复核。源端版本、大小写设置、GTID 模式和实例身份在两次采样间须一致。

### 获授权后运行全量

在 `$RUN/plan.json` 填写已通过前置检查的完整提交，以及含 A 的获准全量的 CDB BackupId、准确文件名和字节数。下列值均为虚构示例。实例类型可填高可用版、集群版、单节点、基础版、三节点、本地盘或云盘。不要填实例 ID 或下载链接。

```json
{
  "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "instance_type": "高可用版",
  "backup_id": 12345,
  "backup_name": "example.sql",
  "backup_bytes": 12345678
}
```

确认整实例下载、恢复和后续归档均在授权范围内。旧计划需由 DBA 补充 `backup_id` 正整数。脚本将同一 ID 传给 `doctor` 和 `init`，并复核下载索引。离线材料检查通过后绑定计划、候选、配置和 A，回放检查还绑定 B。每次运行 `doctor`、`init` 和 `sync` 前重新比对候选及本阶段材料。材料变化时停止并复核。

```bash
python3 scripts/cdb_acceptance.py check --materials full --run-dir "$RUN"
python3 scripts/cdb_acceptance.py full --run-dir "$RUN" --live
```

逻辑恢复要求独立空目标。物理恢复首次复制完成后退出 3，按第 4 节启动同一数据目录的目标并准备回放账号，再执行同一条 `full` 命令。**只有报告确认基线 A 后才可写入 B。**

### 获授权后回放及复跑

按第 5 节执行 B，保存 `source-B.tsv`。在 `$RUN/boundary.json` 写入覆盖 B 最后一条 DDL 的源 binlog 文件、偏移和已核实的本次 DML、DDL 的 GTID。多段 GTID 使用 MySQL 标准格式，去掉换行和空格。源库 `gtid_mode=OFF` 时省略 `gtids`。使用源端文件名，勿填下载包名、目标库位点或含其他事务的差集。

```json
{
  "file": "mysql-bin.000123",
  "offset": 45678,
  "gtids": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:101-102"
}
```

```bash
python3 scripts/cdb_acceptance.py check --materials replay --run-dir "$RUN"
python3 scripts/cdb_acceptance.py replay --run-dir "$RUN" --live --attempts 6 --interval 300
```

`check --materials replay` 会复查 A。没有 S0 时仅检查材料，不能确认 B 的日志系列和先后关系。离线检查只写本地验收记录，不能推进实测阶段。

示例最多执行 6 轮，等待时每隔 300 秒再查。默认仅一轮，每个候选命令的超时为 7200 秒，可用 `--timeout` 调整。每轮核对状态、连续批次、归档实物摘要和边界。覆盖 B 后自动查询目标、核对适用的 GTID，再次执行 `sync` 并复查结构、行值和位点。仅等待归档或复跑恰逢新归档时自动进入下一轮。按授权截止时间设置轮数和超时。

| 退出码 | 含义和操作 |
| --- | --- |
| 0 | 本阶段通过。`check` 和 `full` 单独通过都不能证明增量通过 |
| 3 | 等待物理目标启动、归档覆盖 B 或无新归档窗口，保留原目录，按提示重跑同阶段 |
| 1 / 130 | 校验失败、超时或中断。按第 8 节处理，核对本地日志与最后可信位点，禁止盲目续跑 |
| 2 | 参数错误或未明确授权。`full`、`replay` 必须传 `--live`，`check` 禁止传该选项 |

### 复核报告

`$RUN/acceptance/report.md` 和 `evidence.json` 累计记录各轮命令、退出码、UTC 时间、受控日志编号、摘要、脱敏位点和结论。`checkpoint.json` 只在本机用于校验前后阶段的一致性。不要编辑或提交这些文件。更换候选包、源库、镜像或验收数据时使用新目录重新验收。遇到异常时不要覆盖原目录。

报告只使用选定字段，原始日志、凭据、完整 UUID、测试行和下载地址不写入报告。按第 7、8 节单列 Bark 的实收结果，补充执行人、授权与复核信息。脚本不会发送通知、注册调度、安装工具或关闭 Issue。

### 异机离线复核

在复核机仅准备脱敏的 `evidence.json`、从可信渠道取得的对应平台候选包、`SHA256SUMS` 和 `build-info.txt`。无需目标工作目录、凭据或 PyYAML。

```sh
python3 -B scripts/verify_acceptance.py /path/to/evidence.json --dist /path/to/trusted-dist
```

格式 1 核对候选提交及包摘要、下载身份匹配、A/B 差异、从 S0 到 S1 的批次与日志、B 边界、适用的 GTID 和复跑。只读输入，不执行候选。退出 0 表示所给材料一致，1 表示失败、矛盾或缺项，2 为参数错误，3 为等待，4 为演练，5 为只能核实构建或缺少完整回放的旧证据、阶段记录。演练以构建记录或报告中任一标记为准。旧报告无需补交。

材料比对不能为证据来源背书，无法判断是否真实到场、是否实际收到了 Bark 或是否有权操作。维护者需另查授权、内部记录和设备实收。本工具不改动 P0-18 的人工结论。

### 本地验证脚本

第一条命令只用本地命令替身和合成样本。第二条还需已缓存的 `mysql:8.0` 镜像、本机 MySQL 客户端和 Docker，运行两个临时实例，通过回环 API 替身驱动真实 Go CLI。测试使用临时候选包装程序和虚构凭据，不读取真实验收目录。两种结果均不能作为真实 CDB 验收证据。

```bash
python3 -B -m unittest discover -s scripts -p 'test_cdb_acceptance.py' -v
MYSQL_BACKUP_SYNC_INTEGRATION=1 go test -count=1 -timeout=4m -run '^TestIntegrationCDBAcceptance$' -v .
```

## 3. 在源库固定基线 A

所有写入 SQL 只由获准的 DBA 在**隔离源库**执行。先核对控制台实例和连接身份，确认测试库为空且无同名表。每段只执行一次，出错立即停，禁止覆盖旧表。目标端只用 `target18` 和 `snapshot18` 查询。

```sql
SELECT VERSION(), @@GLOBAL.gtid_mode, @@GLOBAL.lower_case_table_names;
CREATE TABLE cdb_accept18.probe (
  id INT PRIMARY KEY,
  amount INT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
START TRANSACTION;
INSERT INTO cdb_accept18.probe VALUES (1,10),(2,20);
COMMIT;
```

- [ ] 在源库执行以下三条查询，保存结构、行数和有序结果作为 A。预期两列、两行，值为 `(1,10)`、`(2,20)`。B 完成后也运行同一组查询。两次均由 DBA 记录时间及时区、文件和偏移，MySQL 8.0 使用 `SHOW MASTER STATUS;`，8.4 使用 `SHOW BINARY LOG STATUS;`，受限时提供可复核的归档事务边界。

```sql
SHOW CREATE TABLE cdb_accept18.probe;
SELECT COUNT(*) FROM cdb_accept18.probe;
SELECT * FROM cdb_accept18.probe ORDER BY id;
```

- [ ] 等待包含 A 的真实整实例全量成功。记录类型、脱敏标识、时间、字节数和可用的云端摘要。保持测试表不变直到目标 A 通过。源端查询时的位点只作参照，实际起点取自备份。

## 4. 通过官方 API 下载并恢复 A

后续命令逐条运行。记录时间、命令、退出码和对应日志编号。除指定的 Bark 测试外，非零退出立即停下排查。出现“已有任务持锁，本轮跳过”不算执行成功。

- [ ] 走**逻辑恢复**时，用下列查询核对目标身份及空库。走**物理恢复**时，跳过这条 SQL，由 DBA 确认目标端口未监听和数据目录为空。

```bash
target18 --execute="SELECT @@server_uuid, @@datadir, VERSION(), @@GLOBAL.gtid_mode,
  @@GLOBAL.lower_case_table_names;
  SELECT COUNT(*) FROM information_schema.schemata
  WHERE schema_name NOT IN ('mysql','information_schema','performance_schema','sys');"
```

- [ ] 逻辑目标用户库数须为 0。两条路径均运行下列命令。看到“环境检查通过”、退出 0，工具版本和空间符合预期，且“候选全量”对应 A 才继续。将示例 ID 换成获准的同一全量 ID，无法确认就停。不要加 `--backup-file`、`--adopt` 或使用 `setup`。

```bash
run18 doctor --backup-id 12345
```

- [ ] 执行 `init` 恢复全量，再用 `status` 读取状态。

```bash
run18 init --backup-id 12345
run18 status
```

- [ ] **物理恢复需两次初始化**。首次显示“已复制物理备份”和 `init waiting` 时，退出 0 也还没有完成。由 DBA 核对属主、隔离设置和启动参数，在配置的端口启动同一数据目录的目标，准备回放账号并核对目标身份。再运行一次上面的 `run18 init --backup-id 12345`、`run18 status`。
- [ ] 在本机核对 `$RUN/work/downloads/*.full` 的文件标识、`bytes = size` 和本地 `sha256`。云端提供 MD5 时须通过校验，未提供时注明。`init` 最终输出“已初始化”，`status` 显示 `init success`、无待确认回放。记录备份位点 S0（文件名、字节偏移）和 GTID 适用情况，确认与初始回放位点相同。
- [ ] 保存**目标 A**，逐项对照源库 A。表结构、行数、主键值差异均为 0 才允许写 B。

```bash
snapshot18 > "$RUN/target-A.tsv" && cat "$RUN/target-A.tsv"
```

## 5. 写入 B，等待真实归档并连续回放

- [ ] DBA 在**隔离源库**的同一会话执行下列 SQL。确认更新、删除、插入各影响 1 行，DDL 成功。再执行第 3 节的三条对照查询，记录 B 的事务结束边界。此后冻结测试表，直至复跑结束。

```sql
SET @before18 = @@GLOBAL.gtid_executed;
START TRANSACTION;
UPDATE cdb_accept18.probe SET amount=11 WHERE id=1;
DELETE FROM cdb_accept18.probe WHERE id=2;
INSERT INTO cdb_accept18.probe VALUES (3,30);
COMMIT;
ALTER TABLE cdb_accept18.probe ADD COLUMN stage INT NOT NULL DEFAULT 7;
SELECT GTID_SUBTRACT(@@GLOBAL.gtid_executed, @before18);
```

- [ ] B 应有 `stage INT NOT NULL DEFAULT 7`，共 2 行，依次为 `(1,11,7)`、`(3,30,7)`，主键 2 不存在。保存 B 的 `SHOW CREATE TABLE`。GTID 开启时，若期间还有其他事务，请 DBA 从归档确认本次 DML 和 DDL 的准确 GTID，不直接使用混合差集。
- [ ] 确认从 S0 所在文件到 B 的 DDL 提交所在文件均已切分、上传、可下载，记下连续文件范围。低写入量可能延迟[归档上传](https://cloud.tencent.com/document/product/236/47121)。在授权窗口内可按归档进度重复下面两条命令，逐批记录起止位点。未覆盖 B 时出现“当前没有可接续的新归档”仅表示等待，超过窗口记未完成。

```bash
run18 sync
run18 status
```

- [ ] 核对**归档连续性**。须有真实归档下载记录，至少一轮 `sync` 输出“已回放至”且退出 0。核对 `work/logs/` 里“开始回放归档”“回放位点已保存”和 `work/downloads/*.json` 的文件范围、大小与摘要。第一批从 S0 开始，各批按文件偏移或轮转连续接续。末位点 S1 已覆盖 B 的提交和 DDL，`status` 为 `sync success`，无待确认回放。若 S1 晚于 B，须能证明期间测试表没有其他写入。用工具记录的源文件位点对账，勿用目标自身的 binlog 坐标。
- [ ] 保存**目标 B** 并与源库冻结的 B 逐项对照，要求结构、行数和三项主键检查全部相符。适用时，在目标查询 `SELECT GTID_SUBSET('本次已核实的源事务集合', @@GLOBAL.gtid_executed);`，替换引号内占位值，预期 `1`。只用文件位点时写明原因。参见 [MySQL GTID 函数](https://dev.mysql.com/doc/refman/8.0/en/gtid-functions.html)。

```bash
snapshot18 > "$RUN/target-B.tsv" && cat "$RUN/target-B.tsv"
```

## 6. 无新归档时复跑

- [ ] 确认云端未新增可接续归档。保存 S1，复跑一次并对比前后数据。可只读核对 `work/state.json` 中 `position` 的 `file`、`offset` 和可选的 `next`，不要比较会变化的运行时间与日志路径。

```bash
run18 sync
run18 status
snapshot18 > "$RUN/target-repeat.tsv" && diff -u "$RUN/target-B.tsv" "$RUN/target-repeat.tsv"
```

- [ ] `sync` 输出“当前没有可接续的新归档”，`diff` 没有输出，两者退出码均为 0。回放位点仍为 S1，无待确认批次。若刚好出现新归档，先核对该批次和新位点，再选择无新归档窗口重测。

## 7. 单列 Bark 实际投递

- [ ] 无授权时写“未验证，未发送”，跳过本节。获准时仅向指定测试设备发一次。主配置继续关闭通知。失败通知包含实例标识、阶段和错误，使用虚构信息和全新空工作目录触发可控失败。
- [ ] 将 [`examples/config.yaml`](../examples/config.yaml) 另存为 `$RUN/bark-test.yaml`。保留示例的 `cdb-example`、回环目标和地域。把两个凭据路径改成 `$RUN` 下不存在的测试文件的绝对路径，`work_dir` 指向 `$RUN/bark-work` 的绝对路径。只在这份配置启用 `notifications.bark`，填写获准的 HTTPS `server_url` 和独立 `0600` 设备密钥文件的绝对路径。再次核对所有值和收件设备。
- [ ] 在这个未初始化的工作目录只运行以下命令。程序应在连接云端或数据库前返回“请先用 init”，预期退出 1 并触发失败通知。

```bash
"$BIN" sync --config "$RUN/bark-test.yaml"
printf 'Bark test exit=%d\n' "$?"
```

- [ ] 检查 `bark-work/logs/` 的“Bark 已受理”，并在约定接收窗口内由设备持有人确认收到一条消息，核对时间和运行 ID。两者均满足才记通过。请求失败或设备未收到记失败。单纯 HTTP 成功、日志受理或模拟服务均不能证明实收。

## 8. 异常处理与脱敏记录

- [ ] 权限、身份、摘要、位点或版本不符即停。日志缺口、恢复中断、提交不明或数据差异时，先 `run18 status`，保留原工作目录和目标，记录最后可信位点。按 [恢复中断与镜像重建](../README.md#全量恢复中断)及 [ADR 0002](adr/0002-verify-replay-before-resuming.md) 排查。禁止跳过缺口、手改状态或对残缺目标重复导入。
- [ ] 将下表复制到受控验收记录，按轮次填写。原始配置、密钥、签名链接、备份、SQL、日志、完整 UUID 和设备截图留在受控环境。共享记录只保留别名、必要的位点数值、摘要、脱敏结论和受控证据编号。结束后由负责人按授权回收临时权限并按约定处置数据。

| Issue 18 验收项 | 应记录的预期和操作 | 实际结果、退出码、证据编号 |
| --- | --- | --- |
| 1. 身份与环境 | 日期及时区、执行和复核人、授权范围、提交、包名与 SHA256、系统架构、实例类型、源和目标版本、客户端和恢复工具版本、格式、位点类型 | 待填 |
| 2. 全量 | `doctor → init → status`，全量别名、字节数、摘要校验、S0、GTID、A 结构与两行均一致 | 待填 |
| 3. 增量 | 每轮 `sync → status`、归档范围、S0 → B 边界 → S1、GTID 证据、B 的 DDL / 行数 / 新增 / 更新 / 删除差异各为 0 | 待填 |
| 4. 复跑 | 无新归档，`sync` 退出 0，S1 不变，`diff` 为空 | 待填 |
| 5. Bark | 授权与测试命令、预期退出 1、受理和设备实收时间、运行 ID 对应，单列通过 / 失败 / 未验证 | 待填 |
| 6. 复核 | 真实 CDB 结论、未验证组合、失败及重试、遗留风险、证据位置、复核意见 | 待填 |

至少一组真实全量、连续增量和无新归档复跑有通过证据，Bark 结果已单列，脱敏报告经维护者复核后，才将对应的实测组合写入[发布说明](../CHANGELOG.md#验收记录)。未实测的版本、格式或平台不得标为已支持。
