# Issue 跟踪

需求和任务使用 `.scratch/` 下的 Markdown 文件。

- 每个功能使用 `.scratch/<feature-slug>/`，需求文档为 `spec.md`。
- 每张任务单独立存为 `issues/<NN>-<slug>.md`，从 `01` 编号。
- 文件顶部用 `Status:` 记录分诊状态，取值见 `triage-labels.md`。
- 评论按时间顺序追加到文件末尾的 `## Comments` 小节。
- 发布时按上述路径创建文件。读取时使用给定路径，或在对应功能目录内按编号查找。

## Wayfinder

- 路线图存为 `.scratch/<effort>/map.md`，记录笔记、已作决定和待澄清事项。
- 子任务沿用 `issues/<NN>-<slug>.md` 命名，正文记录待回答的问题。`Type:` 取 `research`、`prototype`、`grilling` 或 `task`。
- 用 `Blocked by: NN, NN` 记录依赖。所列子任务都达到 `resolved` 后，当前任务才解除阻塞。
- 按编号领取最早的未领取、未阻塞、未完成任务，先保存 `Status: claimed` 再开始。
- 完成后在 `## Answer` 下写入答案，将状态设为 `resolved`，并在路线图中追加决定摘要和链接。
