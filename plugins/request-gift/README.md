# request-gift plugin（Bywork 第一个 plugin 原型）

RM 在 VIP Task 上为客户申请礼物。原则是**确定性逻辑放在核心，AI 只做边缘辅助**：AI 只负责预填和解释依据；资格判定、审批路由、下发和结果处理全部由确定性代码完成；只有 RM 在右侧表单点击才能提交。

## 目录

| 路径 | 作用 | 对应流程图节点 |
|---|---|---|
| `plugin.json` | 元数据、适用角色、绑定的 Task Type、所需权限、发布阶段 | — |
| `entries.json` | AI Chat suggested action、Task List 行操作、Task Detail 操作区、`/request-gift` 命令；所有入口指向同一个 action | 按信号配置入口 → RM 点击 |
| `skills/request-gift/` | SKILL.md + 预填口径 + 回复模板 | Request Gift Skill 按 Task Type 预填，AI Chat 展示依据 |
| `ui/gift-request-form.json` | 右侧 Extension 表单：字段 1:1 来自 VIP OPS schema，字段来源徽标，提交仅限人工 | 打开右侧可编辑 Extension；RM 核对、修改、提交 |
| `mcp.json` | 依赖的平台原子能力和调用方限制；plugin 自身只有 3 个工具，没有提交工具 | — |
| `hooks/hooks.json` | 高风险写操作只允许 workflow 调用、提交需要人工点击、记录字段来源、写入 Task History、禁止承诺性话术 | 全链路记录在原 Task History |
| `workflow/gift-request.workflow.yaml` | 提交后的状态机声明 | 校验 → 三项直发条件 → ITSM / 下发 → 结果 |
| `server/giftrequest/` | Go 参考实现：状态机、资格判定、表单校验、幂等、agent 工具、内存适配器、单元测试 | 全部确定性节点 |
| `server/cmd/`、`server/internal/` | 可部署的服务：MCP 入口（3 个工具）、表单/回调/心跳 HTTP 接口、MySQL 存储层，见 `server/README.md` | — |
| `evals/cases.jsonl` | skill 的评测用例（预填正确性、话术约束、边界情况） | — |

## 状态机

```
DRAFT ──(round 1 且三项通过)──────────────────────────► DISPATCHING ─► SUCCESS
  │                                                   ▲            ├► DISPATCH_PENDING ─(超时)► DISPATCH_PENDING_TIMEOUT
  └─(任一未通过/无法确认)─► PENDING_APPROVAL ─(批准)──┘            └► FAILED
         ▲         │   ├─(拒绝)► REJECTED
         │         │   └─(打回)► RETURNED ─(修改后重新提交，round+1)─┐
         │         └─(建单失败，重试耗尽)► ITSM_CREATE_FAILED ─(重试)──┤
         └─────────────────────────────────────────────────────────┘
```

## 与原流程图一致的规则

- 首次有效提交且三项都通过才免审，直接下发；重新提交（round ≥ 2）一律走 ITSM 审批。
- 数据无法获取时视为“未确认通过”（`UNKNOWN`），走 ITSM。
- 权限或表单校验失败：阻止提交，记录原因；重新提交时校验失败，状态保持 RETURNED。
- 下发结果为 Pending 时保持 Pending，按原操作继续查询；Failed 时记录 VIP OPS 返回的实际规则和失败原因。

## 补充的分支（原流程图没有，`workflow.yaml` 中标注了 [补充]，均可在 config 中关闭）

1. ITSM 建单失败：自动重试 N 次，仍失败则进入 `ITSM_CREATE_FAILED`，RM 可以重试，round 不变。
2. Pending 设上限：查询次数或时长超限后进入 `DISPATCH_PENDING_TIMEOUT`，通知 RM 和 VIP OPS；之后到达的回调仍可结束这个状态。
3. 审批通过后、下发前重新做防重校验：防止审批期间客户已从其他渠道收到同类礼物。
4. 调用下发接口时网络出错，按 Pending 处理并用同一个幂等键查询，不判定失败、也不重发。

## 需要和 VIP OPS / 产品确认

- 8 个字段的真实 schema（`devFallback` 中的字段是占位）
- Case 类 Task 的 gift_type 口径
- Failed 之后 RM 能否重新发起；Rejected 之后是否有冷却期
- 下发 Pending 的超时时长

## 运行

状态机目前由 Go 服务驱动（`service.go` 是唯一来源，`workflow.yaml` 只当文档），引擎支持等待外部回调后再迁移。

```bash
cd server && go test ./... -race -cover
cd server && PLATFORM_ADAPTERS=dev go run ./cmd/request-gift   # 本地起服务，详见 server/README.md
```

## 接入平台需要实现的适配器

`server/giftrequest/ports.go` 中的接口一一对应平台原子能力：`TaskStore`、`VIPProfiles`、`GiftHistory`、`EligibilityConfig`、`FormSchemas`、`ITSM`、`VIPOps`、`Repository`。`Repository` 已有 MySQL 实现（`server/internal/mysqlrepo`），含 `unique(task_id) where state is open`、基于 version 的乐观锁和幂等键主键；`ITSM`、`VIPOps`、`FormSchemas` 有 HTTP 适配器（`server/internal/extclient`），目前对接模拟服务（`server/cmd/mock-external`），测试环境见 `server/deploy/test`；其余适配器还只有本地替身。
