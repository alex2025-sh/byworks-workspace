# Bywork 企业 AI 工作台：架构要点

## 分层

| 层 | 参考 | Bywork 中的对应 |
|---|---|---|
| 交互层 | ChatGPT / Claude（对话、Projects、Artifacts） | 三栏工作台：左侧导航、中间对话（编排）、右侧工作台（业务对象） |
| Agent harness | Claude Code（agent loop、上下文管理、权限） | 与 ByDevs 共用的 AI core，按会话加载已启用的插件 |
| 插件 | Claude Code plugin | Skills + MCP + scripts + hooks + 命令 + 表单 + 工作流引用 |
| 确定性执行 | — | Bywork workflow 引擎 / Task Type，负责强一致流程 |
| 原子能力 | MCP servers | 业务语义级的读 / 写 / 计算能力，由研发维护，Agent 和 workflow 共用同一套 |

## 原则

1. **确定性逻辑放核心，AI 只做边缘辅助。** AI 负责预填、解释和起草；资格判定、路由、状态流转由代码完成。
2. **AI 提议，人提交。** 写操作只能由人在右侧工作台点击发起，并由平台级 hooks 强制执行。
3. **原子能力只建一层，供 Agent 和 workflow 两方使用。** 数据口径和权限统一在能力层校验。
4. **全链路可追溯。** 用同一个 trace id 串起对话、表单、工作流和外部系统；每个会话都记录所用插件的版本。

## 工作台布局

- **通用模式**：中间是 AI 对话，右侧是业务对象（表单、客户 360、Task History）。
- **IM 模式**：中间是 RM 与 VIP 的会话，只有一个对外回复框；右侧是 AI 助手，明确标注内部区域、客户不可见。AI 内容只能"插入"回复框，由 RM 编辑后发送。外部沟通必须走企业通道并归档。

插件的发现和管理见 [plugin-ux.md](plugin-ux.md)。
