# 从全量备份到本地镜像

本工具把腾讯云 CDB 的全量备份恢复到专用 MySQL 实例，再按源事务顺序回放已归档的 binlog。开发和测试账户只读本地镜像。需要试写时，连接另一台可写的开发库。两者的职责见[术语表](../GLOSSARY.md)和[本地镜像约定](design.md#本地镜像)。

## 数据从哪里来

```mermaid
flowchart TD
    subgraph cloud["腾讯云 CDB"]
        api["DescribeBackups 与 DescribeBinlogs"]
        objects["全量备份与归档 binlog"]
    end
    subgraph local["本地主机"]
        timer["可选的系统调度器"] -->|每小时 sync| cli["mysql-backup-sync"]
        cli -->|查询列表| api
        api -->|临时下载地址| cli
        cli -->|按地址请求| objects
        objects -->|下载并校验| work["工作目录 · 文件、索引、状态、日志"]
        cli -->|保存批次及位点| work
        localfile["已有的本地全量"] --> restore["逻辑导入或物理恢复工具"]
        work -->|全量| restore
        restore --> mirror["专用本地镜像"]
        work -->|连续归档| tools["mysqlbinlog 与 mysql"]
        tools -->|单连接回放| mirror
        reader["开发与测试账户"] -->|只读| mirror
        reader -->|独立写入| dev["开发库"]
    end
    cli -.->|失败时可选通知| bark["Bark 服务"]
```

[CDB 客户端](../cdb.go)用官方列表 API 取得临时链接，选择规则见[取链决策](adr/0001-download-backups-via-cloud-apis.md)。[下载器](../download.go)先写临时文件，在链接过期后重新核对对象。文件大小、可用的云端全量 MD5 及[本地 SHA256](../cache.go)用于检验内容。索引不保存签名链接。归档有切分和上传间隔，[系统调度](../schedule.go)每小时触发一次查询，不能据此保证延迟上限。

[命令入口](../main.go)负责写任务互斥、执行日志、结果和可选 Bark 通知。通知失败保留原任务结果。工作目录通过[状态文件](../state.go)关联源实例与已初始化的目标 UUID，状态和归档都应按私有资料管理。

## 如何确定增量起点

| 路径 | 操作与核对 | 写入目标的时机 |
| --- | --- | --- |
| 云端全量 | [向导](../setup.go)在同一轮复用预检选中的 ID。独立的 doctor 和 init 默认分别选择最新可用全量，要固定时两者都传相同的 `--backup-id`。指定对象失效或校验信息变化时停止 | 在选定对象下载完成并通过相应恢复检查后 |
| 本地全量 | 两个命令均传 `--backup-file`，文件须属于同一源实例。略过全量取链，仍检查归档 | 与云端全量共用[恢复流程](../restore.go) |
| 接管 | [接管逻辑](../adopt.go)从已有 SQL、物理位点文件或 `--backup-position` 取得可信起点。配合 `--adopt`，先由操作者确认已恢复的快照一致 | 初始化只核实身份和位点，后续 sync 才应用增量 |

逻辑路径向无用户库的独立目标导入带位点的 SQL。物理路径要求 Linux、匹配的 XtraBackup 工具、停止的目标及独立空数据目录。解包、准备并复制后记录待复验，操作者启动相同数据目录、准备账户，再执行 `init`。复验目录、目标、起始归档及可用 GTID 后才写入初始回放位点。起始归档仍未出现时，首次回放前再核对事务边界。已确认日志缺口须停止。独立 `init` 不运行增量，`setup` 在初始化完成后进行首次同步。

## 一个回放批次

```mermaid
sequenceDiagram
    participant J as sync
    participant C as CDB 与本地缓存
    participant S as state.json
    participant T as 解码与导入工具
    participant M as 本地镜像
    J->>S: 读取已确认位点及待确认批次
    J->>M: 核对目标身份与已有 GTID
    J->>C: 查询归档并核对连续性、轮转及事务边界
    alt 没有可接续的新归档
        J->>S: 只更新成功时间和运行结果
    else 有连续归档
        J->>S: 原子保存待确认批次，保留旧位点
        J->>T: 调用 mysqlbinlog 解码连续文件
        T->>M: 一个 mysql 连接按序应用并提交各事务
        alt 工具成功且适用的 GTID 已核实
            J->>S: 原子保存新位点及数据时间，清除待确认批次
        else 进程中断或结果不明
            J->>S: 下次读取原位点和待确认批次
            J->>M: 可核实时查询已执行的源 GTID
            alt 整批已提交
                J->>S: 直接确认位点
            else 可续跑且归档和 GTID 复验通过
                J->>T: 重送该批，由目标跳过已执行的 GTID
                T->>M: 完成剩余事务
                J->>M: 再次核实整批 GTID
                J->>S: 确认后保存新位点
            else 没有可靠证据
                J->>J: 停止并保留现场
            end
        end
    end
```

[同步流程](../sync.go)合并本地索引和云端列表，用[归档解析](../binlog.go)与[事务边界](../transaction.go)检查起点、顺序及轮转。连续范围确定后先持久化待确认批次，再让 [mysqlbinlog 和 mysql](../mysql.go) 通过管道回放。一批可能包含多个独立提交，进程中断后只看旧文件位点无法判断哪些事务已经提交。

重启时优先处理待确认批次。只有批次能凭 GTID 核实，才按图中路径继续。缺少证据、目标身份变化、日志不连续或复验失败时停止。保留工作目录与旧实例，无法核实或补齐时按[重建步骤](../README.md#全量恢复中断)另建镜像。详见[续跑决策](adr/0002-verify-replay-before-resuming.md)。

可以沿[正常回放](../integration_test.go)、[物理等待与复验](../physical_acceptance_test.go)、[提交后中断](../replay_integration_test.go)三组测试核对以上路径。
