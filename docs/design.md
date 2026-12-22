# 首版设计

设计基线日期为 2026-12-07。文中的命令和配置均为首版方案。

## 项目形态

项目独立维护和发布，首版为 Go CLI，面向腾讯云 CDB 到本地 MySQL 的单向同步。自动下载全量与增量时使用云厂商官方 API 取链，首次恢复也可直接读取已下载的完整备份。 [取链决策](adr/0001-download-backups-via-cloud-apis.md)

`tccli`、`curl` 和 `mysqlbinlog` 的组合适合验证接口、备份文件和回放链路。独立 CLI 将过期取链、大文件续传、下载进度和回放状态做成可复用逻辑，便于发布和接入第二家云。全量还原与 binlog 解码继续复用与备份格式、源库版本相匹配的工具。

腾讯云模块负责查询备份、分页和取链。同一套下载、进度和本地回放流程处理它返回的文件。接入阿里云时，再根据两家的文件格式、链接生命周期及异步导出流程提炼接口。

## 本地镜像

本地镜像是独立的 MySQL 实例，由同步任务写入源库变更。开发和测试以只读方式访问镜像，写操作使用另一个 MySQL 实例作为开发库。

工作目录保留未完成的下载，以及仍需核对或回放的归档。`status` 显示工作目录的磁盘占用和可清理的归档，由操作者决定何时删除。只有完整回放、回放位点已落盘且续跑无需再读取的归档才列为可清理。重建可以通过官方 API 从 CDB 重新取得可接续的全量和连续归档。

## 配置文件

一份 `config.yaml` 对应一个 CDB 源实例和一个独立的本地镜像。默认路径为 `~/.config/mysql-backup-sync/config.yaml`，可用 `--config` 指定。下例使用 Linux 路径，向导会写入当前机器上的绝对路径。

```yaml
version: 1
source:
  provider: tencent-cdb
  region: ap-guangzhou
  instance_id: cdb-xxxxxxxx
  credentials_file: /home/sync/.config/mysql-backup-sync/tencent-cloud.yaml
target:
  host: 127.0.0.1
  port: 3307
  user: backup_sync
  mysql_defaults_file: /home/sync/.config/mysql-backup-sync/mysql.cnf
work_dir: /home/sync/.local/share/mysql-backup-sync
tools:
  mysql: /usr/bin/mysql
  mysqlbinlog: /usr/bin/mysqlbinlog
notifications:
  bark:
    server_url: https://api.day.app
    device_key_file: /home/sync/.config/mysql-backup-sync/bark-device-key
```

- `version` 用于校验配置格式。加载时校验必填项、未知字段、路径和端口。`target` 使用本机回环地址，`tools` 记录客户端绝对路径，使终端和系统任务调用相同的工具。物理恢复另填 `restore.datadir`，指定本地镜像的绝对数据目录。
- `source.credentials_file` 保存专用 CAM 凭据的 `secret_id` 和 `secret_key`，只授予查询全量备份和归档 binlog 所需的权限。`target.mysql_defaults_file` 保存 MySQL `[client]` 密码。向导隐藏输入，凭据文件以 `0600` 创建。调用 `mysql` 时显式传入目标地址、端口和用户，用 `--defaults-file` 读取密码，并通过 `MYSQL_TEST_LOGIN_FILE` 将登录文件路径定位到应用的私有目录。 [MySQL 客户端选项文件](https://dev.mysql.com/doc/refman/8.4/en/option-files.html)
- `work_dir` 存放全量备份、归档 binlog、未完成的下载、`logs/`、`state.json` 和 `run.lock`。`state.json` 由程序原子更新，记录初始化进度、回放位点、待确认的回放批次和最近运行结果。完成初始化后，以源实例标识和目标 MySQL 的 `server_uuid` 核对工作目录归属。更换源实例或本地镜像时，使用新的工作目录重新初始化。
- `notifications.bark` 为可选配置，填写设备已注册的 Bark 服务地址和密钥文件路径，支持官方服务及自建 HTTPS 服务。密钥文件由运行账户以 `0600` 权限保存。 [Bark 推送教程](https://github.com/Finb/Bark/blob/master/docs/tutorial.md) · [Bark 自建服务](https://github.com/Finb/Bark/blob/master/docs/deploy.md)

## 引导式部署

首版发布 macOS 和 Linux 的 Go 二进制。准备专用本地 MySQL 后，在同一环境运行 `mysql-backup-sync setup`。物理恢复在配有兼容 XtraBackup 的 Linux 主机或 Mac 上的 Linux 虚拟机内完成。若实例只提供可下载的物理备份，同步任务也部署在该 Linux 环境。macOS 原生可恢复的备份格式以样本验证结果为准。 [CDB 物理备份恢复](https://cloud.tencent.com/document/product/236/33363)

1. **配置。** 先确定工作目录并打开本次运行的日志文件，再录入源地域、实例 ID 和目标连接，复用已有凭据文件或交互录入并保存。启用 Bark 时隐藏输入设备密钥，检查服务地址和密钥文件。
2. **检查并安装。** 首次初始化前选择从 CDB 下载全量备份、使用已下载的文件，或接管已恢复的镜像。云端下载调用 `DescribeBackups`，试读候选备份并检查下载空间。本地恢复检查文件的可读性和文件头。接管检查镜像连接和备份位点。三种方式都用 `DescribeBinlogs` 查询归档，检测所需命令，自动安装缺项并复验。逻辑恢复检查目标连通性与用户库是否为空。物理恢复先检查数据目录和工具，目标启动后再校验连接。
3. **初始化。** 由操作人确认恢复全量，或确认现有镜像已恢复到所选备份位点，再运行 `init`。物理恢复要求目标 MySQL 已停机且数据目录为空，复制完成后由操作人启动镜像并配置本地回放账户，续跑 `init` 完成校验。校验通过才保存初始回放位点。 [XtraBackup 恢复要求](https://docs.percona.com/percona-xtrabackup/8.4/restore-a-backup.html)
4. **验证并启用定时。** `init` 成功后先执行一次 `sync`，再由操作人确认启用每小时任务。向导显示任务状态及日志位置。对已初始化的镜像重跑 `setup` 时，复验环境后执行 `sync`，并复用已注册的任务。已有部署流程可用同一份配置直接运行 `doctor`、`init` 和 `sync`。

## 环境检查与自动安装

`setup` 默认补齐缺失的命令。独立运行 `doctor` 查看检查结果，执行 `doctor --install` 补齐缺项。先核对配置中的绝对路径，再查找 `PATH` 和包管理器的安装目录。同步需要 Oracle MySQL 的 `mysql` 和 `mysqlbinlog`。按实际全量备份再检查 `xtrabackup`、`xbstream`、`qpress` 等恢复工具。备份元数据缺少版本时，由向导确认源库和目标库版本再选包。 [CDB 物理备份恢复](https://cloud.tencent.com/document/product/236/33363)

| 环境 | 自动安装方式 |
| --- | --- |
| macOS | 通过 Homebrew 安装经过兼容性验证的版本化客户端配方，例如 `mysql-client@8.4`。用 `brew --prefix` 定位命令。 [Homebrew 配方](https://formulae.brew.sh/formula/mysql-client@8.4) · [Homebrew 命令文档](https://docs.brew.sh/Manpage) |
| Ubuntu、Debian | 通过 APT 从已启用的软件源选择兼容的客户端包。物理恢复按版本安装 Percona 的 `percona-xtrabackup-80`、`percona-xtrabackup-84` 等工具包，按归档格式补齐解压工具。 [MySQL 软件仓库](https://repo.mysql.com/apt/) · [XtraBackup 8.0 安装](https://docs.percona.com/percona-xtrabackup/8.0/apt-repo.html) · [XtraBackup 8.4 安装](https://docs.percona.com/percona-xtrabackup/8.4/apt-repo.html) |

安装器按系统、架构和版本选择已验证的包，打印安装清单后调用包管理器。APT 先检查包事务，安装范围限于客户端、恢复工具及其依赖，需要管理员权限时使用系统的 `sudo`。安装后重新检查工具的版本和可执行路径，并将绝对路径写入 `tools`。已有兼容命令直接复用。遇到缺少包管理器、缺少兼容包或权限不足时，向导报告具体阻塞和可用的官方安装入口，修复后可重跑。

## 运行方式

首版采用单次执行的 CLI。系统每小时整点启动 `sync`，一轮处理完成后进程退出。手动补跑执行同一条命令，两种入口使用同一运行账户、配置和工作目录。调度任务使用绝对路径启动二进制，并显式传入 `--config`。

| 环境 | 每小时触发方式 |
| --- | --- |
| macOS | 用户级 `launchd` LaunchAgent，使用 `StartCalendarInterval` 的 `Minute=0`。登录后生效，睡眠期间错过的任务在唤醒时补跑。 [Apple 定时任务文档](https://developer.apple.com/library/archive/documentation/MacOSX/Conceptual/BPSystemStartup/Chapters/ScheduledJobs.html) |
| Linux | `systemd --user` 的 `.timer` 启动 `Type=oneshot` 的 `.service`。设 `OnCalendar=hourly` 和 `Persistent=true`，补跑错过的触发。需要在注销后继续运行时，检查该运行账户是否启用了 linger。 [systemd.timer](https://www.freedesktop.org/software/systemd/man/latest/systemd.timer.html) · [loginctl](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html) |
| 已有调度器 | 直接定时执行 `mysql-backup-sync sync --config /绝对路径/config.yaml`。 |

`init` 和 `sync` 共用工作目录的进程锁，锁覆盖恢复和回放子进程。`sync` 使用已复验的工具路径，缺少命令时记录失败并退出。没有新归档时返回成功，有任务持锁时记录本次跳过，日志缺口或无法确认提交结果时返回失败。下一轮从已确认的回放位点核对目标状态和日志连续性，核对通过后补齐仍保留的归档。`status` 显示最近初始化或同步的结果、回放位点和日志路径。

## 执行日志

手动和定时执行统一将日志写入 `<work_dir>/logs/`。每次 `setup`、`doctor`、`init` 或 `sync` 创建一个 `0600` 的 JSON Lines 文件，文件名使用时间、命令和运行 ID。向导内的检查、安装、恢复和首次同步共用本次 `setup` 的日志。配置加载失败时尝试在配置文件同级的 `logs/` 记录原因，日志文件无法创建时由标准错误报告。`init` 和 `sync` 在日志文件可写后才开始恢复或回放。

日志记录起止时间、结果、安装包和版本、下载与校验结果、回放位点，以及失败阶段和外部命令退出码。终端显示即时下载进度，文件保留阶段摘要。API 和外部命令错误提取可安全记录的字段，过滤云凭据、MySQL 密码、签名下载链接和 SQL 内容。

## 失败通知

- 启用 Bark 后，手动和定时运行沿用同一规则。`setup`、`doctor`、`init` 或 `sync` 在本轮最终失败时尝试推送一次，向导内的子步骤由本轮向导统一报告。同一原因导致连续多轮失败时，每轮各尝试一次。重试后成功、没有新增归档和因持锁而跳过的运行按各自结果记录到文件日志。
- 推送按 `mysql-backup-sync` 分组，携带命令、源实例 ID、失败阶段、脱敏后的错误摘要和运行 ID。用运行 ID 查找本地日志。Bark 设备密钥、云凭据、MySQL 密码、签名下载链接和 SQL 内容在通知正文和日志中均做过滤。
- 先记录原始执行结果，再用独立的 5 秒超时向 Bark 发起 HTTPS `POST /push`，在 JSON 请求体传入 `device_key`。HTTP 状态为 `2xx` 且响应中的 `code` 为 `200` 时记录为已受理。通知失败单独写入本次日志，命令按原始执行错误返回。通知依赖可加载的 Bark 配置和密钥，相关加载错误通过文件日志或标准错误定位。 [Bark 推送 API](https://github.com/Finb/bark-server/blob/master/docs/API_V2.md) · [Bark 响应格式](https://github.com/Finb/bark-server/blob/master/router.go)

## 第三方依赖

| Go 依赖 | 用途 |
| --- | --- |
| `github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cdb` 和 `common` | 官方 CDB API 客户端及请求签名。使用 `cdb/v20170320` 的 `DescribeBackups` 和 `DescribeBinlogs`。 [腾讯云 Go SDK](https://github.com/TencentCloud/tencentcloud-sdk-go) |
| `go.yaml.in/yaml/v3` | 读写配置文件，使用 `KnownFields` 检查未知字段。 [YAML 包文档](https://pkg.go.dev/go.yaml.in/yaml/v3) |
| `golang.org/x/term` | 识别交互终端、隐藏凭据输入。 [终端包文档](https://pkg.go.dev/golang.org/x/term) |
| `golang.org/x/sys/unix` | 用 `Flock` 实现 macOS 和 Linux 的进程互斥。 [Go 扩展系统包](https://pkg.go.dev/golang.org/x/sys/unix) |

用 Go 标准库 `flag` 处理子命令参数，`net/http` 和 `io` 下载并统计进度，`os/exec` 启动 MySQL 工具和包管理器，`encoding/json` 保存运行状态，`log/slog` 将结构化日志写入文件。Bark 推送复用 `net/http` 和 `encoding/json`。 [Go 日志包](https://pkg.go.dev/log/slog#NewJSONHandler)

外部工具是版本兼容的 MySQL `mysql` 和 `mysqlbinlog`。连通性和位点查询复用 `mysql` 的批处理模式。全量恢复按实际备份格式使用 `xbstream`、`qpress` 等解包解压工具。物理恢复还需要与备份版本匹配的 `xtrabackup`。 [MySQL 批处理](https://dev.mysql.com/doc/refman/8.4/en/mysql-batch-commands.html) · [CDB 物理备份恢复](https://cloud.tencent.com/document/product/236/33363)

## 语言选型

**已确认首版使用 Go。** 官方 Go SDK 提供 `DescribeBackups` 与 `DescribeBinlogs` 的类型和签名逻辑。腾讯云的 CDB 文档目前未列 Rust SDK。Rust 可通过社区的通用客户端或自行实现 TC3 签名调用相同官方 API，需要补齐接口类型并验证鉴权和错误处理。 [腾讯云 CDB SDK 列表](https://cloud.tencent.com/document/api/236/15843) · [CDB 签名参数](https://cloud.tencent.com/document/api/236/15833) · [Rust 社区通用客户端](https://docs.rs/tencentcloud-sdk/latest/tencentcloud_sdk/struct.CommonClient.html)

Go 和 Rust 都支持流式处理与 macOS、Linux 二进制发布。首版的耗时预计主要来自网络下载、磁盘读写和 MySQL 回放，CDB 归档时间另行决定数据延迟。两种实现都需要同一套 MySQL 外部工具和兼容性验证，日志落盘与自动安装也都可直接实现。 [Go 编译目标](https://go.dev/doc/install/source#environment) · [Rust 支持的平台](https://doc.rust-lang.org/rustc/platform-support.html)

阿里云 RDS 有官方 Go SDK，支持首版之后的接入方向。AWS RDS 也有官方 Rust SDK，其取链与回放可行性仍按下文的多云接入条件评估。 [阿里云 RDS Go SDK](https://github.com/alibabacloud-go/rds-20140815) · [AWS RDS Rust SDK](https://docs.aws.amazon.com/sdk-for-rust/latest/dg/rust_rds_code_examples.html)

## 首次全量

1. `init` 可使用 `--backup-file` 直接读取同一 CDB 实例的完整本地备份。自动下载模式则调用 `DescribeBackups`，选择一份可下载且格式兼容的整实例备份，下载后校验文件。两种方式都从备份读取一致性时点对应的备份位点，若准备阶段才能得到位点，则在准备完成后读取并核对。 [全量备份 API](https://cloud.tencent.com/document/api/236/15842)
2. 恢复到独立的本地镜像。物理备份用匹配的 Percona XtraBackup 在 Linux 环境准备与恢复，位点可从备份中的 `xtrabackup_binlog_info` 取得。逻辑备份以实际文件格式和可验证的备份位点为准。 [CDB 物理备份恢复](https://cloud.tencent.com/document/product/236/33363) · [CDB 逻辑备份恢复](https://cloud.tencent.com/document/product/236/33364) · [XtraBackup 位点](https://docs.percona.com/percona-xtrabackup/8.0/point-in-time-recovery.html)
3. 只有全量恢复完成、起点核对通过后，才为这组源实例和本地镜像保存初始回放位点。无法取得可用全量、无法确认起点或起始日志已缺失时，初始化报告原因并停在增量回放之前。

CDB 的可下载范围受实例类型和备份类型影响。腾讯云文档列出的单节点云盘与云盘版手动快照暂不支持下载。实际实例能否提供兼容的逻辑或物理全量，需要核对 API 返回和下载样本。若没有可用的已有备份，另行核对实例是否支持创建可下载的备份。 [CDB 下载范围](https://cloud.tencent.com/document/product/236/80318) · [CDB 创建备份 API](https://cloud.tencent.com/document/api/236/15844)

## 接管已恢复的本地镜像

`init --adopt` 跳过全量下载和恢复，使用已恢复快照的 binlog 文件名及字节偏移。操作人可直接提供 `--backup-position`，也可通过 `--backup-file` 从原始 SQL 备份或 `xtrabackup_binlog_info` 读取位点。备份记录了 GTID 集时，还会核对本地 MySQL 已执行的 GTID。

`doctor --adopt` 检查归档列表。`init --adopt` 在起始归档可用时进一步读取文件，核对偏移和已有的前序 GTID 证据。确认日志缺口时拒绝初始化。校验通过后，记录目标 `server_uuid` 和初始回放位点，后续由 `sync` 统一回放。起始日志尚待归档时，后续运行会在回放前完成检查。已绑定的镜像保留当前回放位点，重复执行接管沿用现有进度。

## 下载与进度

- 全量及 binlog 使用同一套下载流程。终端显示当前文件、已下载大小、总大小、速度和预计剩余时间。总大小未知时显示已下载量与速度。下载完成后分别报告校验和恢复或回放状态。
- 下载写入临时文件，按 API 或 HTTP 报告的大小和可用校验信息检查。校验完成后文件才进入可恢复、可回放状态。
- 中断后保留部分文件。链接过期后，按云厂商备份标识通过官方 API 重新取链。服务端正确响应 Range、返回的偏移与本地文件一致时续传。否则重新下载该文件。进度以实际已保存的字节为准。
- 查询、取链或下载遇到临时网络错误、限流或暂时性服务端错误时，重试失败的步骤。一轮运行合计最多重试两次，耗尽后报告失败，启用 Bark 时推送一次。已确认的日志缺口或无法核实的提交结果直接按本轮失败处理。
- 下载日志注明实例、备份标识或回放范围。签名链接只在下载请求中使用。

## 每小时增量

1. `sync` 通过 CDB `DescribeBinlogs` 分页查找从回放位点开始的已归档文件，验证日志连续性。本轮只处理扫描范围内已确认连续的归档，范围确定后新上传的文件由下一轮从已确认的回放位点继续查询。以回放位点选取增量可覆盖开始时间较早、刚上传完成的文件。 [binlog API](https://cloud.tencent.com/document/api/236/15843)
2. 下载并校验新增归档，从已确认的位点开始回放。涉及多个 binlog 文件时，用 `mysqlbinlog` 按源端日志与事务顺序读取，并交给同一个目标 MySQL 连接。 [MySQL 回放文档](https://dev.mysql.com/doc/refman/8.4/en/mysqlbinlog.html)
3. 为下载和回放保存各自的状态。开始回放前原子记录待确认的批次范围。使用文件位点时，确认整批已提交后，再原子更新回放位点并清除待确认记录。回放中断后，以目标已执行的源事务 GTID 或等效证据核实已提交范围，并确认日志连续后再续跑。若提交结果无法核实、存在日志缺口或源库切换后无法确认连续性，保留原回放位点并停止回放。启用 Bark 时按本轮失败发送通知。 [回放恢复决策](adr/0002-verify-replay-before-resuming.md)

首版验证使用文件位点初始化和正常同步的路径。自动续跑优先验收保留源事务 GTID 的组合，同时核对全量快照和目标 GTID 集合是否对应。 [MySQL GTID 生命周期](https://dev.mysql.com/doc/refman/8.4/en/replication-gtids-lifecycle.html)

每小时是查询频率。CDB 文档说明 binlog 通常写满 256 MB 后才切分并上传，低流量期间可能连续几轮没有新增归档。本轮正常结束，之后从已确认的回放位点补齐可接续的增量。只有确认缺少必要的历史归档时才报告日志缺口。若运营要求固定时段切档，由源库运维单独决定轮转方式，工具继续通过同一官方 API 获取归档。 [CDB 日志归档](https://cloud.tencent.com/document/product/236/47121)

## 镜像重建

确认本地文件与 CDB 上的归档仍无法共同补齐日志缺口时，由操作人选用一份可接续的全量备份，在空的独立 MySQL 实例和新的工作目录中执行 `init`，再运行 `sync` 补齐增量。核实数据和回放位点后，由操作人切换读取连接和调度任务。

## 多云接入顺序

| 云数据库 | 全量与增量路径 | 首版后的安排 |
| --- | --- | --- |
| 腾讯云 CDB | `DescribeBackups` 取全量链接，`DescribeBinlogs` 取归档日志链接。 | 首版以在实际实例上验证通过的全量备份格式为起点。 |
| 阿里云 RDS MySQL | `DescribeBinlogFiles` 可返回日志链接。高性能本地盘通过 `DescribeBackups` 取得可下载全量，符合条件的云盘实例可通过 DMS 高级下载任务转换后取链。 | 优先作为第二个接入，并验证全量文件可否与归档 binlog 位点衔接。 [日志 API](https://www.alibabacloud.com/help/zh/rds/developer-reference/api-rds-2014-08-15-describebinlogfiles) · [全量 API](https://www.alibabacloud.com/help/zh/rds/apsaradb-rds-for-mysql/api-rds-2014-08-15-describebackups-mysql) · [高级下载 API](https://www.alibabacloud.com/help/zh/dms/developer-reference/api-dbs-2021-01-01-createdownload) |
| AWS RDS for MySQL | 官方 binlog 下载流程使用 `mysqlbinlog` 直连，原生快照通过 API 导出到 S3 得到 Parquet。 | 当前的官方 API 取链回放模式无法直接覆盖。后续接入时重新确认允许的备份获取方式。 [binlog 下载](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_LogAccess.MySQL.Binarylog.html) · [快照导出](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_ExportSnapshot.html) |

## 实施前核对与验收

### 正式发布门槛

首版正式发布前，至少用一个真实 CDB 实例的一份可恢复全量备份和连续归档，通过官方 API 完成取链、下载、全量恢复和增量回放，并核对镜像数据与回放位点。发布说明列出已验证组合的源端和目标 MySQL 版本、备份格式、位点类型和部署环境。维护者已确认真实 CDB 验收通过，正式候选的一致性及可公开的组合明细见[验收记录](../CHANGELOG.md#验收记录)。

### 可重复测试

本地集成测试使用 Docker MySQL 8.0 生成备份和 binlog。腾讯云替身按官方列表接口返回备份元数据和测试文件地址，Bark 替身记录已提交的 HTTPS 请求并模拟受理或失败。执行方法见 [README](../README.md#本地集成测试)。真实 CDB 的备份交付格式和位点、本地部署依赖以及真实设备收信在对应的环境验收。

- 初始化可以下载并恢复全量，恢复结果与备份位点一致。
- 指定已下载的本地全量时，可完成预检与恢复，并继续通过官方接口查找归档。用缺少备份位点的本地文件验证导入前会停止。
- 接管手工恢复的镜像时，验证无效位点会被拒绝，正确信息可从备份位点直接开始增量回放。重复执行接管保留已推进的回放位点。
- 下载中断并重启后，进度与已下载字节一致。模拟链接过期，能重新取链并在服务端支持时续传。
- 顺序回放一批包含新增、更新、删除和结构变更的日志，确认本地结果。模拟 MySQL 提交后、回放位点落盘前中断，分别验证能确认提交范围时安全续跑、证据不足时保留原位点并报告失败。
- 模拟日志缺口、恢复失败和没有新增归档，分别验证位点保持、失败状态及正常退出。
- 验证向导可重复运行，初始化成功后才启用定时任务。以运行账户触发一次系统任务，核对凭据读取、日志和状态。手动补跑与定时触发重叠时，只有一个进程进入回放。
- 验证缺少命令时能够自动安装并定位兼容版本。复跑时复用已安装的工具。安装失败时记录原因和退出码，校验通过才进入恢复。
- 验证手动和定时运行均写入独立日志文件，失败可按日志路径定位。用测试凭据、签名链接和回放 SQL 验证日志过滤规则。
- 验证同一原因连续导致三轮失败时，每轮分别尝试推送一条 Bark，重试后成功和正常跳过只写文件日志。模拟 Bark 超时或返回失败，核对原始错误、退出码和回放位点，并检查通知正文和日志的脱敏结果。
- 模拟临时网络失败和限流，验证一轮总计最多重试两次，成功后继续当前步骤，耗尽后报告一次失败。
- 模拟现有日志缺口无法补齐，验证用新全量在空实例和新工作目录重建，并在切换前核对新镜像的回放位点。
- 模拟存在积压、且在本轮范围确定后又上传新归档的情况，验证本轮在已确认范围结束，下一轮接续回放。核对同一轮内的多个文件按顺序通过同一个 MySQL 连接回放。
- 核对 `status` 显示工作目录占用，只将已完整回放、位点已落盘且续跑用不到的归档列为可清理。
