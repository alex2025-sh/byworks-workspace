# byworks-workspace

Bywork 企业 AI 工作台：把各业务的 SOP、数据能力和流程打包成插件（Skills + MCP + scripts + hooks + 表单 + 工作流），在统一的三栏工作台里使用。

## 目录

| 路径 | 内容 |
|---|---|
| `plugins/request-gift/` | 第一个插件原型：VIP 礼物申请（AI 预填 → RM 提交 → 直发或 ITSM 审批 → VIP OPS 下发），含 Go 参考实现与测试 |
| `design/workbench/` | 工作台设计稿源文件（通用模式、IM 模式、应用市场、开发者控制台），[在线原型](https://claude.ai/artifact/DzG7eTP8qca6kBtheQFWiA) |
| `docs/architecture.md` | 分层与设计原则 |
| `docs/plugin-ux.md` | 插件交互设计：业务人员如何发现和使用，研发如何开发、测试和发布 |

## 新增插件

1. 在 `plugins/<name>/` 下按 `plugins/request-gift` 的结构组织：`plugin.json`、`entries.json`、`skills/`、`ui/`、`mcp.json`、`hooks/`、`workflow/`、`evals/`。
2. 有服务端代码时放在 `plugins/<name>/server/`，并把插件名加入 `.github/workflows/plugins.yml` 的 matrix。
3. 提交 PR。CI 会校验 JSON/YAML，并运行 `gofmt`、`go vet` 和 `go test -race`。

```bash
cd plugins/request-gift/server && go test ./... -race -cover
```
