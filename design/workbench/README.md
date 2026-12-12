# 工作台设计稿

可交互原型（Claude Design 画布）：https://claude.ai/artifact/DzG7eTP8qca6kBtheQFWiA

| 文件 | 内容 |
|---|---|
| `Main.dc.html` | 通用模式：Task 对话 + Request Gift 表单；本会话插件开关、`+` 菜单、`/` 命令面板、AI 推荐插件卡片 |
| `IM.dc.html` | IM 模式：RM 与 VIP 会话，AI 助手在右侧，插入回复后由 RM 发送 |
| `Marketplace.dc.html` | 应用市场：推荐、浏览、详情（数据权限、启用范围）、安装、申请审批 |
| `DevConsole.dc.html` | 开发者控制台：规范校验、本地开发命令、Playground、Evals 对比、发布流水线与回滚 |
| `canvas.json` | 画布布局 |

这些 `.dc.html` 是画布的源文件，依赖画布运行时，无法直接用浏览器打开。请通过上面的链接查看和试用；源文件放在这里用于评审和留档。示例数据（人名、指标、产品名）都是虚构的。
