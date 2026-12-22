# MySQL Backup Sync

MySQL Backup Sync 是一个采用 [Apache License 2.0](LICENSE) 的 Go 命令行工具，用于把云端 MySQL 的备份下载到本地，并持续更新独立的 MySQL 镜像。

首版面向腾讯云 CDB。首次初始化可从 CDB 下载全量备份、恢复已下载的本地文件，或接管已恢复的本地镜像。自动下载通过腾讯云官方 API 取链，后续每小时查询并回放可接续的归档 binlog。下载过程显示进度，回放中断后先核实已提交的范围再续跑。

首版尚未发布。真实 CDB 和 Bark 实际投递均已通过维护者人工验收。正式候选包与实测版本的一致性仍待核对，详见[验收记录](CHANGELOG.md#验收记录)。

[工作原理与架构图](docs/architecture.md) 说明初始化路径、回放批次及中断后的处理。遇到同步、调度或通知问题时，先看[排障手册与常见问题](docs/operations.md)。

## 构建与运行

使用 Go 1.26 构建，准备一个独立的本地 MySQL 实例后运行向导。

```sh
go build .
./mysql-backup-sync --version
./mysql-backup-sync setup
```

顶层 `--version` 无需配置。普通源码构建显示 `dev`、`commit=unknown`、`built=unknown` 和运行平台。候选包包含版本、完整提交及 UTC 构建时间，快照版本带 `-snapshot-` 后缀。

首次运行时，向导会让你选择从 CDB 下载全量备份、使用已下载的本地文件，或接管已恢复的本地镜像。向导检查本地环境和初始化所需的信息，按需安装兼容的客户端，再引导初始化和定时任务注册。

### 非交互配置

将[主配置](examples/config.yaml)、[腾讯云凭据模板](examples/tencent-cloud.yaml.example)和 [MySQL 选项模板](examples/mysql.cnf.example)复制到仓库外的专用目录（例如 `~/.config/mysql-backup-sync/`），去掉文件名末尾的 `.example`。已有配置请使用另一空目录。先用 `chmod 600` 设置两个凭据文件权限，再在本地填入专用账户凭据。替换虚构实例、地域、端口和全部绝对路径，示例不能直接用于真实恢复。

目标必须是独立的本地镜像，开发和测试账户仅读取。每个镜像使用独立工作目录。默认采用逻辑恢复并关闭 Bark。仅在 Linux 物理恢复时填写 `restore.datadir`。先执行 `doctor`，确认预检结果、目标身份和可用空间，再按需执行后续命令。

```sh
./mysql-backup-sync doctor --config /path/to/config.yaml
./mysql-backup-sync init --config /path/to/config.yaml
./mysql-backup-sync sync --config /path/to/config.yaml
./mysql-backup-sync status --config /path/to/config.yaml
```

独立执行 `doctor` 和 `init` 默认各自选择最新可用的同模式全量。要固定同一份，在两条命令都加 `--backup-id 12345`（替换为获准的 CDB 正整数 ID），核对预检显示的 ID、名称、类型和大小。向导在同一次运行内会锁定预检候选。指定对象失效时停止，不能与本地文件或接管选项合用。已初始化或已复制的工作目录不能切换 ID，旧记录复验可省略此参数。

已有同一 CDB 实例的完整备份时，可在 `setup`、`doctor` 或 `init` 中用 `--backup-file` 为本次运行指定文件。初始化仍会核对备份位点，并从 CDB 检查可接续的归档 binlog。

```sh
./mysql-backup-sync init --config /path/to/config.yaml --backup-file "/path/to/full backup.sql"
```

逻辑恢复需要一份带有可信 binlog 文件和偏移的完整 SQL 备份。配置 `restore.datadir` 后走 Linux 物理恢复流程，向导将备份复制到专用的空数据目录。按目标运行账户整理文件所有权，启动 MySQL 并准备好回放账户后，再次执行 `init` 完成位点校验。

### 接管已恢复的本地镜像

如果已经将同一 CDB 实例的快照恢复到本地 MySQL，运行 `setup` 并选择第 3 项「接管已恢复的本地镜像」。向导只用备份位点初始化回放，随后执行一次增量同步。已有配置时，也可用命令行接管并手动同步。

```sh
./mysql-backup-sync init --config /path/to/config.yaml --adopt --backup-position 'mysql-bin.000123:456'
./mysql-backup-sync sync --config /path/to/config.yaml
```

填写与本地镜像一致的快照位点（源 MySQL 的 binlog 文件名和字节偏移）。也可用 `--backup-file` 代替 `--backup-position`，提供带此位点的原始 SQL 备份（支持 gzip 压缩），或单独的 `xtrabackup_binlog_info` 文件。接管只读取文件中的位点元数据，跳过全量下载和恢复。可先用同样的参数执行 `doctor` 预检。起始日志尚未归档时，后续运行会继续查询，发现日志缺口时会报告失败。

接管位点必须对应已恢复快照的事务边界。工具检查 MySQL v4 格式的归档、GTID 或匿名事务、独立 DDL、行变更和提交事件。遇到事务中途的偏移、未闭合事务、XA 或无法识别的事件会停止。起始日志还在等待归档时，首次回放前补做校验。

## 离线状态

`mysql-backup-sync status --config /path/to/config.yaml --json` 输出一个脱敏对象，无需云端或数据库连接。省略 `--json` 查看包含本地路径的中文状态。配置、源绑定或状态错误时退出非零，标准输出为空。查询成功与上次命令成功分开判断。

```json
{"version":1,"phase":"initialized","position":{"file":"binlog.000003","offset":157,"next":"binlog.000004"},"pending":null,"last":{"time":"2026-01-01T00:00:00Z","command":"sync","outcome":"success"},"last_sync_at":"2026-01-01T00:00:00Z","last_advance_at":null,"work_bytes":1024}
```

格式版本 1 的 `phase` 依次可为未初始化 `uninitialized`、恢复中断 `interrupted`、待启动复验 `awaiting_target`、已初始化 `initialized`、待确认 `pending`。位点的 `offset` 是字节偏移，`next` 为轮转目标。去掉 CDB 前缀，自定义日志系列用摘要代号，不能用代号接管。待确认的 `start`、`end` 不计入已确认位点。时间用 RFC3339，大小为逻辑字节，未知或无对应记录用 `null`，同一版本允许增加字段。

最近同步成功 `last_sync_at` 记录 `sync`（含向导内首次同步）成功完成的时间，空轮询也更新。最近位点推进 `last_advance_at` 只随已确认回放位点一起保存，包括中断后核实已提交的批次。仅初始化、持锁跳过和预检都不会刷新它们。旧状态首次读取时未知。复验成功后若后续查询失败，已保存的推进仍有效。

已回放源事件 `source_event_at` 采用已确认范围中最后一个 XID、COMMIT 或可识别独立 DDL 的 binlog 事件头时间，精度为秒。距该事件的秒数为 `source_event_age_seconds`。这项指标无法说明源库最新提交时间或实时复制延迟。仅轮转时沿用旧值。状态 `source_event_status` 为 `known`、`no_event`（无记录）、`missing_timestamp`（事件时间为零）或 `clock_skew`（时间在未来）。后三种情况下秒数为 `null`。

- 写入很少时，即便所有归档均已回放，距上次写入的秒数也会增加。
- 日志仍待归档时，最近同步成功时间会更新，位点与源事件时间不变。
- 已看到更晚归档但中间缺失时，报告日志缺口并停止。先保留现场核对连续性。

### 磁盘盘点

`status` 和 `status --json` 的 `storage.categories` 按全量、归档、临时下载、恢复临时目录、日志、元数据及其他统计普通文件路径，各类逻辑字节之和等于 `work_bytes`。不跟随符号链接。活动写入或文件变化时请稍后重查，`complete=false` 表示有未核实项。

`storage.candidates` 只计已保存为完整回放、同系列早于当前文件且索引、大小可核对的归档。全量供重建，临时文件供续传或复验，均保留。`storage.archives[].reason` 说明当前文件、待确认、未回放或身份不明等原因。盘点不重读大文件正文，不能替代摘要复核。

### 只读清理预览

```sh
./mysql-backup-sync cleanup --dry-run --keep-last 1 --config /path/to/config.yaml
```

仅预览。两个参数都必填。按日志序号额外保留最近 N 个候选，0 也会保护当前文件和未回放文件。候选 10、20、30 字节时，保留最近 1 个预计回收 30 字节。逐个复算候选 SHA256，工作目录持锁、恢复中、待确认或索引异常时停止。总数按逻辑字节估算，受文件系统分配、硬链接与快照影响，实际可用空间可能不同。不会移动文件或安装清理任务。

## 版本预检

首版按 MySQL 8.0 及以上版本预检，自动安装接受 8.0、8.4。项目要求 `mysql` 与 `mysqlbinlog` 使用同一系列，客户端不低于目标系列。能读到源版本时，目标和解码器不能低于源系列。物理恢复在 Linux 上使用与备份源同系列的 XtraBackup 和 xbstream，遇到 `.qp` 文件还需要 qpress。仅回放不检查恢复工具。

以上是预检规则。源版本缺失时请向源库管理员核对 `SELECT VERSION()` 和备份对应版本。Docker 样本已验证 MySQL 8.0 的逻辑恢复、接管及 XtraBackup 8.0 物理恢复。真实 CDB 的实测版本和备份格式以对应的验收记录为准。

## 全量恢复中断

先运行 `status`。若显示物理复制完成，启动同一数据目录的目标 MySQL 并准备回放账户，沿用原配置执行 `init` 复验。若显示全量恢复未完成，停止对该镜像的调度，保留旧实例、工作目录、状态和日志，不手改位点或接管残缺数据。

1. 准备新的空 MySQL 实例和独立工作目录，复制配置后替换目标、凭据路径、`work_dir` 及适用的 `restore.datadir`。
2. 在新配置上运行 `doctor`、`init` 和 `sync`。需要本地全量时向前两条命令传入同一份可信的 `--backup-file`。
3. 确认新目标的 `server_uuid` 与旧实例不同。用 `status` 核对回放位点和待确认状态，对照同一事务边界的表结构、行数与关键记录。再次同步，确认没有重复写入。确认无误后再切换读取连接和调度，旧实例留待人工处理。

起始日志待归档时可以等下一轮。云端过期但本地保留可信归档时，`sync` 会合并连续的本地文件。遇到日志缺口、源切换后序号冲突、缓存摘要不符或无法核实的提交时，先保留旧工作目录。若无法取得可核实的连续归档，按上述流程从新全量重建，避免直接修改 `state.json` 跳过缺口。

## 贡献与安全报告

参与开发请阅读[贡献指南](CONTRIBUTING.md)与[行为准则](CODE_OF_CONDUCT.md)。普通问题请使用[缺陷表单](.github/ISSUE_TEMPLATE/bug_report.yml)或[功能建议表单](.github/ISSUE_TEMPLATE/feature_request.yml)，提交代码前对照 [PR 清单](.github/PULL_REQUEST_TEMPLATE.md)。

疑似安全漏洞请按[安全策略](SECURITY.md)通过 GitHub Private Vulnerability Reporting 私密报告。不要在公开 Issue 或 PR 中披露漏洞。提交任何材料前请移除凭据、签名链接、实例标识、个人数据、SQL 和原始备份。

## 提交前检查

实际配置、备份和工作目录应放在仓库外。仓库内临时运行可使用根目录下的 `.local/` 或 `work/`。其他自定义路径先在本机 `.git/info/exclude` 中按仓库相对路径排除，再用 `git check-ignore -v --no-index -- 路径` 确认规则。只向 `examples/` 和 `testdata/` 放入脱敏示例或合成数据。

提交前运行 `git status --short --untracked-files=all` 和 `git diff --cached --name-only` 检查候选路径。用 `git ls-files -ci --exclude-standard` 单独查找已经跟踪却命中忽略规则的文件。若发现敏感文件，暂停提交，仅向维护者报告路径，确认移出索引的范围并轮换可能泄露的凭据。

## 基础检查

推送、PR 和候选构建会先运行 `python3 -B scripts/check_notices.py`，核对 [第三方软件声明](THIRD_PARTY_NOTICES.md) 与 `go.mod` 的模块及版本。此检查只需要 Go 和 Python 标准库，不下载依赖。Dependabot 的 Go 升级 PR 会自动同步已有模块的版本号，并在新提交上重跑 Go 和 Docker 检查。手动同步和许可证复核见[更新 Go 依赖](CONTRIBUTING.md#更新-go-依赖)。

在项目根目录运行 `bash scripts/check.sh`，与 Linux 和 macOS 的 CI 共用入口。脚本检查 `gofmt -l .`、`go vet ./...`、`go test -count=1 -cover -v ./...` 和 `go build -o /dev/null ./...`。测试日志分别显示执行与跳过的用例及语句覆盖率。基础检查关闭集成测试开关，无需 Docker 或真实凭据。

脚本检查与 Docker 演练统一使用 Python 3.11，先在虚拟环境安装 `python3 -m pip install 'PyYAML>=6,<7'`。运行 `python3 -B scripts/check_acceptance.py` 自动发现 `scripts/test_*.py`，核对必跑名称并拒绝跳过。离线测试可按输出中的测试名称用 unittest 单独复现。PR、推送及候选工作流共用基础检查。

[性能基线与复测方法](docs/benchmarks.md) 包含本地 HTTP 下载、缓存复核、归档解析和隔离 MySQL 单文件与跨文件回放的测量范围与样本参数。

## 本地集成测试

准备 Docker 的 `mysql:8.0` 镜像，并将主机上兼容的 Oracle MySQL 客户端 `mysql` 和 `mysqlbinlog` 放到 `PATH`。

与 PR 相同的入口是 `python3 scripts/integration.py logical` 和 `python3 scripts/integration.py physical`。后者还需准备 `percona/percona-xtrabackup:8.0`。脚本列出镜像标识和工具版本，按 Go 测试事件核对必跑清单。缺失或跳过子用例也会失败。每次运行使用独立 Docker 标签，仅回收该次临时实例和卷。逻辑清单包含 `TestIntegrationCDBAcceptance`，用两个隔离 MySQL 和本地 CDB 替身检查按 ID 恢复、等待、两批回放及复跑。使用本机 Docker 上下文。失败时查看未通过的测试名与代码行，按下方命令缩小 `-run` 范围，私有工作目录不上传。以下是单独调试命令。

```sh
MYSQL_BACKUP_SYNC_INTEGRATION=1 go test -run '^TestIntegration(Full|LocalFull|Adopt|GTID|FilePosition)' -count=1 -v ./...
```

测试会启动临时 MySQL 实例，生成全量和 binlog 样本，通过模拟的腾讯云 API 和 Bark HTTPS 服务运行实际命令。测试覆盖逻辑全量、接管手工恢复的镜像、链接过期重取与续传、GTID 续跑、文件位点不明时停止，以及失败的推送记录。

物理恢复测试额外使用 `percona/percona-xtrabackup:8.0` 镜像。`TestIntegrationPhysicalCDBAcceptance` 在该 Linux 镜像内调用 Python 3.12（或 python3）与本机 PyYAML 的纯 Python 模块，先复制，等待独立 MySQL 启动，再复验、回放和复跑。只挂载生成的测试目录和本轮数据卷。

```sh
MYSQL_BACKUP_SYNC_INTEGRATION=1 MYSQL_BACKUP_SYNC_PHYSICAL_INTEGRATION=1 \
  go test -run '^TestIntegrationPhysicalRestore$' -count=1 -v ./...
```

可用 [离线复核命令](docs/cdb-acceptance.md#异机离线复核) 比对既有证据和可信构建材料，无需执行候选程序。

真实环境的[验收清单](docs/cdb-acceptance.md)单独记录 CDB 全量恢复、连续回放、无新归档复跑和 Bark 实际投递。发布前须核对实测提交与包摘要。

## 发布候选包

在包含提交的干净副本中使用 GoReleaser 2.20.6 和 Python 3.9+ 运行 `bash scripts/candidate.sh`。本地预演不创建标签或上传文件。脚本保留已有 `dist/`，用新目录生成四个压缩包、`SHA256SUMS` 和记录提交与工具版本的 `build-info.txt`。脚本还会校验归档内容、二进制目标和本机 `--help`、`--version` 与构建记录的一致性。仅 Linux 支持物理恢复。

手动执行候选工作流时默认仅保存 CI 产物。正式发布前配置 GitHub 的 `release` 环境和审批人，先用选定标签构建候选，核对真实验收记录、提交与包摘要，更新[变更记录](CHANGELOG.md)。正式发布需要再次手动选择已有的 `v` 标签、明确勾选发布，并通过基础检查、集成检查与环境审批。若构建结果有变化，请暂停审批并重新核验。

## 设计文档

- [首版设计与验收条件](docs/design.md)
- [术语表](GLOSSARY.md)
- [ADR 0001 · 通过云厂商官方 API 获取下载链接](docs/adr/0001-download-backups-via-cloud-apis.md)
- [ADR 0002 · 核实回放结果后自动续跑](docs/adr/0002-verify-replay-before-resuming.md)

## 许可证

Copyright 2026 a8ss

本项目原创代码、脚本、文档和配置示例采用 [Apache License 2.0](LICENSE)（SPDX `Apache-2.0`）。依赖保留各自的许可证，详见[第三方软件声明](THIRD_PARTY_NOTICES.md)。两份文件均随二进制包分发。
