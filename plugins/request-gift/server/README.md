# request-gift 服务

把 `giftrequest` 库包成一个可部署的进程。状态机由 Go 服务驱动：`giftrequest/service.go` 是唯一来源，`../workflow/gift-request.workflow.yaml` 只当文档。等 Bywork workflow 引擎能等待外部回调、轮询和处理幂等键后，再迁到引擎驱动。

## 一个进程，两类入口

```
                     request-gift（cmd/request-gift）
Agent harness ─MCP──► /mcp                                 → Tools.Call（3 个工具，没有提交）
右侧表单 ─────HTTP──► PUT  /v1/tasks/{task_id}/gift-request/draft    → SaveDraft（来源 rm）
                      POST /v1/tasks/{task_id}/gift-request/submit   → Submit
                      POST /v1/gift-requests/{id}/resubmit           → Resubmit
                      GET  /v1/gift-requests/{id}                    → 读取申请（仅 Task 负责人）
ITSM ────────HTTP──► POST /v1/callbacks/itsm                         → OnITSMDecision
VIP OPS ─────HTTP──► POST /v1/callbacks/vipops                       → OnDispatchResult
XXL-Job ─────HTTP──► POST /v1/jobs/poll-dispatch?limit=200           → PollPending → PollDispatch
探活 ────────HTTP──► GET  /healthz、/readyz（readyz 会 ping MySQL）
```

| 目录 | 内容 |
|---|---|
| `giftrequest/` | 业务核心（原有），本次只做了小改动，见下文 |
| `internal/httpapi/` | 表单、回调、心跳的 HTTP 接口，错误码映射 |
| `internal/mcpserver/` | 用官方 MCP Go SDK 暴露 3 个工具，Streamable HTTP，无状态 |
| `internal/mysqlrepo/` | MySQL / TiDB 版 `Repository`，表结构在 `schema.sql` |
| `internal/devstub/` | 平台原子能力的本地替身（Task、VIP、ITSM、VIP OPS），全在进程内 |
| `internal/extclient/` | ITSM、VIP OPS 的 HTTP 适配器（`http` 模式用），建单字段写死 |
| `internal/mockext/` | 模拟 ITSM 和 VIP OPS：内存存储，能审批、能回调插件 |
| `cmd/mock-external/` | 模拟服务的 `main`，只用于测试环境 |
| `deploy/test/` | 测试环境：`docker-compose.yml`、`run-local.sh`（不用 Docker）、`e2e.sh` |
| `internal/app/` | 读配置、组装依赖、挂路由；端到端测试也在这里 |
| `cmd/request-gift/` | `main`，优雅退出 |

## 身份和鉴权

身份只来自网关注入的请求头，从不读请求体，也不让模型填：

| 请求头 | 说明 |
|---|---|
| `X-Bywork-Gateway-Token` | 网关和服务之间的共享密钥，表单路由和 `/mcp` 都要求 |
| `X-Bywork-Actor-Id` / `-Kind` / `-Permissions` | 网关认证后的 RM 身份，Kind 必须是 `rm` |
| `X-Bywork-Gesture` | UI 外壳在 RM 点击提交时设为 `click`；没有它提交会被拒（`not_human_gesture`） |
| `X-Bywork-Trace-Id` | 可选，写进 Task History |

ITSM、VIP OPS、XXL-Job 各用一个 Bearer token（`Authorization: Bearer ...`）。任何一个密钥为空，对应路由一律拒绝。

**需要和平台确认**：这些请求头的名字和格式是我按设计对话定的占位，要和网关团队对齐；生产上建议再加 mTLS 或网络策略，只允许网关和这三个系统访问。

## 防重复

1. **同一 Task 只有一条未结束的申请**：`gift_request.open_task_id` 是生成列，申请未结束时等于 `task_id`，结束（REJECTED / SUCCESS / FAILED）后为 NULL，上面建唯一索引。有单测保证这个列表和 `State.Terminal()` 一致。
2. **乐观锁**：每次 `UPDATE ... WHERE id = ? AND version = ?`，影响行数为 0 时返回 `ErrConflict`（HTTP 409）。
3. **幂等键**：`gift_request_idempotency.idem_key` 是主键，一个键只能属于一条申请。同一次点击重试会拿回同一条申请。
4. **先占位再调外部系统**（核心库的改动）：`Submit` / `Resubmit` 在调用 ITSM 或 VIP OPS 之前先保存一次。并发双击时，输掉的那个请求会在乐观锁或幂等键上失败，不会再建第二张 ITSM 单或第二次下发。`TestConcurrentSubmitOnDraftDispatchesOnce`（内存）和 `TestDoubleClickOnMySQLDispatchesOnce`（MySQL）专门测这个。

## 配置（环境变量）

| 变量 | 说明 |
|---|---|
| `PLATFORM_ADAPTERS` | 必填。`dev`：所有外部能力都用进程内替身。`http`：ITSM 和 VIP OPS（含表单 schema）走 HTTP，其余（Task、VIP 档案、礼物历史、阈值）仍用替身 |
| `ITSM_BASE_URL`、`ITSM_API_TOKEN`、`VIPOPS_BASE_URL`、`VIPOPS_API_TOKEN` | `http` 模式必填。现在指向模拟服务，接真实系统时只改这几个值 |
| `MYSQL_DSN` | 例如 `user:pass@tcp(host:3306)/giftrequest?parseTime=true`。为空时用内存存储（重启丢数据） |
| `MYSQL_AUTO_MIGRATE` | `true` 时启动时执行 `schema.sql`（`CREATE TABLE IF NOT EXISTS`）；生产建议用自己的迁移工具跑同一个文件 |
| `GATEWAY_TOKEN`、`ITSM_CALLBACK_TOKEN`、`VIPOPS_CALLBACK_TOKEN`、`JOB_TOKEN` | 各入口的密钥；`dev` 模式下默认是 `dev-gateway` / `dev-itsm` / `dev-vipops` / `dev-job`，`http` 模式必填 |
| `LISTEN_ADDR` | 默认 `:8080` |
| `POLL_BATCH` | 每次心跳最多处理多少条，默认 200 |

## 本地运行

```bash
cd plugins/request-gift/server
PLATFORM_ADAPTERS=dev go run ./cmd/request-gift            # 内存存储
# 或者接本地 MySQL：
PLATFORM_ADAPTERS=dev MYSQL_DSN='gift:gift@tcp(127.0.0.1:3306)/giftrequest' MYSQL_AUTO_MIGRATE=true go run ./cmd/request-gift

H='-H X-Bywork-Gateway-Token:dev-gateway -H X-Bywork-Actor-Id:rm-dev -H X-Bywork-Actor-Kind:rm -H X-Bywork-Actor-Permissions:vip.gift.request -H X-Bywork-Gesture:click'
curl $H -X POST localhost:8080/v1/tasks/task-dev-1/gift-request/submit -d '{"idempotency_key":"c1","fields":{"uid":"U-DEV-1","gift_type":"BIRTHDAY","gift_item":"Tea set","amount_usd":120,"recipient_name":"Demo","delivery_contact":"on file","reason":"Birthday"}}'
curl -X POST -H 'Authorization: Bearer dev-job' localhost:8080/v1/jobs/poll-dispatch
```

`devstub` 里有两个演示 Task：`task-dev-1`（VIP 5、Organic，直发）和 `task-dev-2`（Custom 来源，走 ITSM）。替身 VIP OPS 下发时先回 PENDING，下一次查询回 SUCCESS，方便走通心跳和回调。

## 测试环境（模拟 ITSM 和 VIP OPS）

`PLATFORM_ADAPTERS=http` 时，插件通过 `internal/extclient` 用 HTTP 调 ITSM 和 VIP OPS；`cmd/mock-external` 在一个进程里模拟这两个系统（`/itsm/...` 和 `/vipops/...` 两个前缀），并像真实系统一样回调插件的 `/v1/callbacks/*`。

```
             ┌───────────── 回调 /v1/callbacks/itsm、/vipops ─────────────┐
             ▼                                                            │
request-gift :8080 ──HTTP──► mock-external :9090  (/itsm/api/tickets, /vipops/api/gifts/...)
    │  ▲                         ▲
  MySQL  └── poller（代替 XXL-Job，每 15 秒调一次 /v1/jobs/poll-dispatch）
                                 └── 测试人员：/itsm/mock/tickets/{id}/decision 审批
```

两种起法：

```bash
cd plugins/request-gift/server/deploy/test
docker compose up -d --build && ./e2e.sh     # 插件 :18080，模拟服务 :19090，MySQL :13306
# 不用 Docker（需要 Go；MYSQL_DSN 为空时用内存存储）：
MYSQL_DSN='gift:gift@tcp(127.0.0.1:3306)/giftrequest?parseTime=true' ./run-local.sh
```

`e2e.sh` 走三条流程：`task-dev-1` 直发到 SUCCESS；`task-dev-2` 建 ITSM 单、模拟审批通过、下发到 SUCCESS；`task-dev-2` 审批拒绝到 REJECTED。CI 也会用 `run-local.sh` 跑一遍。

模拟服务的行为：

| 系统 | 行为 | 配置 |
|---|---|---|
| ITSM | 建单要求 `Idempotency-Key`，同一个键返回同一张单（插件用 `申请ID:轮次`）；单号 `MOCK-ITSM-<启动时间>-<序号>` | `MOCK_ITSM_AUTO_APPROVE=30s` 可让每张单自动通过 |
| ITSM | `POST /itsm/mock/tickets/{id}/decision`，body `{"decision":"APPROVED|REJECTED|RETURNED","level":"COE"}`，会立即回调插件，并返回插件的响应 | |
| VIP OPS | 下发按 `idempotency_key` 幂等；`gift_item` 含 `[fail]` 时直接 FAILED（规则 `MOCK_RULE_BLOCKED`），否则先 PENDING | |
| VIP OPS | 查询结果：前 N 次 PENDING，之后 SUCCESS | `MOCK_VIPOPS_PENDING_QUERIES`（默认 0） |
| VIP OPS | 延迟主动推送 SUCCESS；或 `POST /vipops/mock/dispatch-result` 强制 SUCCESS / FAILED 并回调 | `MOCK_VIPOPS_CALLBACK_DELAY=20s` |
| 两者 | `GET /itsm/mock/tickets`、`GET /vipops/mock/dispatches` 看收到的请求 | |

ITSM 建单的字段先写死：表单 `vip-gift-request-v1`、类别 `VIP_GIFT`、优先级 `P3`，详情只带审批需要的 uid、礼物类型、礼物、金额、原因、期望日期；收件人和联系方式不进 ITSM。网关身份头这次没动，测试环境用固定的 `test-gateway`。

## 测试

```bash
go test ./... -race -cover                       # MySQL 相关用例会跳过
MYSQL_TEST_DSN='user:pass@tcp(127.0.0.1:3306)/giftrequest_test?parseTime=true' \
  go test ./... -race -cover -p 1                # 包括 MySQL；-p 1 是因为两个包共用一个测试库
```

CI（`.github/workflows/plugins.yml`）加了 MySQL 8.0 service，会跑全部用例。

## 错误码

| HTTP | `error` | 来源 |
|---|---|---|
| 400 | `bad_request` | 请求体无法解析、有未知字段、缺 `idempotency_key` |
| 401 | `unauthenticated` | 网关密钥或回调 token 不对 |
| 403 | `not_human_gesture` / `forbidden` | 不是 RM 点击；不是 Task 负责人或没有权限 |
| 404 | `not_found` | |
| 409 | `duplicate` / `conflict` / `invalid_state` | 已有未结束申请；并发修改；当前状态不允许 |
| 422 | `validation_failed` | 表单校验失败，`fields` 里列出字段 |

## 还没做的

- **平台适配器**：ITSM、VIP OPS 已有 HTTP 适配器，但接口格式是我们自己定的，接真实系统时要按对方 API 改 `internal/extclient`。`TaskStore`、`VIPProfiles`、`GiftHistory`、`EligibilityConfig` 还只有替身。现在的服务适合联调和测试环境，不能接真实客户。
- **ITSM 轮询兜底**：设计里说没收到 ITSM 回调时轮询兜底，但 `ITSM` 接口还没有查询方法，要等 ITSM 的查询接口确定。
- **ITSM 重复回调**：同一张单的第二次回调现在返回 409 `invalid_state`（VIP OPS 的重复回调返回 200）。要和 ITSM 确认它对非 2xx 是否会无限重试，再决定是否改成 200。
- **部署清单**：有 `Dockerfile` 和测试环境的 `docker-compose.yml`，但都是在没有 Docker 的环境里写的，没实际构建过（同样的流程用 `run-local.sh` 跑通了）；K8s Deployment、Service、密钥按平台模板补。
