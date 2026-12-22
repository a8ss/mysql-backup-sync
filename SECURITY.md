# 安全报告

如果发现凭据泄露、备份被未授权读取或恢复过程可能写入错误目标等安全问题，请勿在公开 Issue、PR、讨论或评论中披露。普通功能问题见[贡献指南](CONTRIBUTING.md)。

## 私密提交

请通过 [GitHub Private Vulnerability Reporting 私密提交漏洞报告](https://github.com/a8ss/mysql-backup-sync/security/advisories/new)。也可打开[安全公告页面](https://github.com/a8ss/mysql-backup-sync/security/advisories)，选择 **Report a vulnerability**。由仓库管理员和获授权的安全负责人接收并协调处理。

若看不到按钮，请先保留材料，等待维护者确认入口可用。不要将报告改投公开渠道。当前没有公布备用邮箱。仓库管理员应核对[功能设置和通知订阅](https://docs.github.com/en/code-security/how-tos/report-and-fix-vulnerabilities/configure-vulnerability-reporting/configure-for-a-repository)。

## 报告内容

- 提供 `mysql-backup-sync --version`、操作系统、恢复方式和受影响的命令。
- 描述触发条件、影响范围、预期行为和实际结果。仅用虚构实例和合成数据说明最小复现步骤。
- **即使私密提交，也请移除凭据、签名链接、实例标识、个人数据、SQL 和原始备份。** 不上传原始 binlog、完整配置、工作目录、Bark 密钥或未经审查的日志。

请在私密报告中继续沟通复现、修复和披露安排。行为准则相关事项请参阅[行为准则](CODE_OF_CONDUCT.md)。
