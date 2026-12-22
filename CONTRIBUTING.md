# 参与 MySQL Backup Sync

请先阅读[行为准则](CODE_OF_CONDUCT.md)。疑似安全漏洞只按[安全策略](SECURITY.md)私密报告，不要创建公开 Issue 或 PR。标题、正文、截图、日志和测试样本均须移除凭据、签名链接、实例标识、个人数据、SQL 和原始备份。复现时用合成数据，不连接生产源或真实通知设备。

## 提交反馈

先查找相关 GitHub Issues。使用[缺陷表单](.github/ISSUE_TEMPLATE/bug_report.yml)说明操作系统、程序版本、恢复方式、位点类型、最小复现步骤和预期与实际结果。用[功能建议表单](.github/ISSUE_TEMPLATE/feature_request.yml)说明使用场景和可验证的验收条件。

`.scratch/` 是维护者的本地任务记录，编号与 GitHub Issue 编号互相独立。外部贡献者直接在 GitHub 讨论和关联 PR，无需领取或更改本地任务。

## 开发和验证

在 macOS 或 Linux 上准备 Go 1.26 和 Python 3.11。Fork 后克隆自己的副本，在仓库根目录新建分支。以下 Python 命令在虚拟环境中执行。

```sh
git switch -c fix/replay-position
go build .
python3 -B scripts/check_notices.py
python3 -m pip install 'PyYAML>=6,<7'
bash scripts/check.sh
python3 -B scripts/check_acceptance.py
```

只格式化自己修改的 Go 文件，例如修改了 `sync.go` 时运行 `gofmt -w sync.go`。基础脚本检查格式、vet、默认测试、覆盖率和构建。脚本测试单独运行。修改行为时请补充可复现的回归测试。

涉及恢复、回放或验收流程时，建议按[本地集成测试](README.md#本地集成测试)准备 Docker、MySQL 客户端和镜像，再运行相关套件。

```sh
python3 -B scripts/integration.py logical
python3 -B scripts/integration.py physical
```

## 更新 Go 依赖

修改 `go.mod` 或处理 Dependabot PR 时，按最终的 `require` 清单（含 `// indirect`）同步[第三方软件声明](THIRD_PARTY_NOTICES.md)。在对应许可证小节中，每个模块单独一行，放在许可证代码块之外。格式示例为 ``- `example.org/module` v1.2.3``。

运行 `python3 -B scripts/check_notices.py` 可离线列出缺少、多余、重复或版本不符的声明。请在同一 PR 中修正，并人工核对上游版权、许可证和 NOTICE 是否有变化。若 Dependabot 因其他 PR 合并而重算版本，请再次核对。

## 提交 PR

1. 对照[提交前检查](README.md#提交前检查)核实改动范围。依赖变化时复核上游许可证、NOTICE 及[第三方软件声明](THIRD_PARTY_NOTICES.md)。
2. 只提交相关文件，推送到自己的 fork，向上游默认分支发起 PR。请确认有权按 [Apache License 2.0](LICENSE) 提交贡献，贡献者保留其原创部分的版权。
3. 按 [PR 模板](.github/PULL_REQUEST_TEMPLATE.md)说明动机、关联 Issue、兼容性和验证结果。列出未运行或跳过的测试、原因及剩余风险。配置、状态或位点语义有变化时，说明升级和回退方式。
