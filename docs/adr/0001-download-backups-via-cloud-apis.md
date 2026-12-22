# 通过云厂商官方 API 获取备份下载链接

已确认于 2026-12-07。

自动下载全量备份和归档 binlog 时，下载链接来自云厂商公开 API。云端取档沿用厂商的 API 凭据、备份权限和下载规则，本地保留下载文件，通过现有 MySQL 工具恢复和回放。首次恢复也可使用已下载的同一源实例全量备份，并从该文件校验备份位点。

MySQL 原生复制和 MySQL Shell 可以直接从源库读取 binlog，并取得更及时的增量。采用归档文件下载后，同步进度受厂商的切分、上传和保留策略影响。腾讯云 CDB 提供取链接口，AWS RDS for MySQL 的官方 binlog 下载路径则使用 `mysqlbinlog` 直连实例。接入新厂商时，需要先核对它能否提供可恢复的全量和可接续的增量。 [CDB 取链 API](https://cloud.tencent.com/document/api/236/15843) · [CDB 日志归档](https://cloud.tencent.com/document/product/236/47121) · [AWS binlog 文档](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_LogAccess.MySQL.Binarylog.html)
