# 预填口径（按 Task Type）

> 由 VIP OPS 维护内容，Bywork 平台维护格式。门槛数字、礼物目录、金额上限**不写在这里**，以 `get_prefill_context` 返回的 schema 和配置为准。

## 通用规则

| 字段 | 来源 | 说明 |
|---|---|---|
| uid | system | 来自 Task 关联的 VIP，只读 |
| recipient_name | system | VIP 资料中的姓名；资料缺失则留空 |
| delivery_contact | rm | 敏感字段，AI 不预填，提示 RM 填写或从 VIP OPS 地址簿选择 |
| expected_date | ai | 有明确日期的信号（生日、周年）取该日期前 3 个工作日；否则留空 |

## VIP_BIRTHDAY

- gift_type：`BIRTHDAY`
- gift_item：在目录中选择与该客户过去 24 个月收到的不同的一项
- reason 模板：`Birthday gift for {tier} VIP. Birthday on {date}.`

## VIP_CHURN_RISK

- gift_type：`RETENTION`
- gift_item：优先选择目录中标记为 retention 的项
- reason：写明触发的流失信号（例如近 30 天净流出、活跃度下降），不写具体资产金额
- 提醒 RM：挽留类礼物通常需要结合沟通计划，建议在 IM 中同步跟进

## VIP_CASE_CREATED / VIP_ONGOING_REVIEW

- gift_type：`CUSTOM`（Case 相关的安抚或致歉礼物）
- reason：写明 Case 类型和当前处理进展，不写 Case 内部敏感细节
- 待 VIP OPS 确认：Case 类礼物的 gift_type 口径（暂按 `CUSTOM`）

## 未列出的 Task Type

只预填通用规则中的 system 字段，其余留空，请 RM 自行选择礼物类型。
