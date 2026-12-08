# ADR-0019：notification-routes 存储路由定义，不声称投递可用

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`design/goddi-v3.8/contracts/openapi.yaml` `SystemNotificationRoutes*`

## 背景

`/api/v2/system/notification-routes` 契约定义五个 CRUD 操作，资源形状为
`{name, kind(webhook|syslog|email), destination, enabled, id, revision}`。
本构建此前一律 404。代码库中没有可信的 SMTP/webhook/syslog sink，
所以无法真实投递告警。

## 决策

实现五个操作的**持久化 CRUD**：路由定义可创建、读取、部分更新、删除、分页列出，
带 revision 与幂等。字段按契约校验：`kind` 限于三个枚举值，`destination` 为
不透明字符串（最长 4096），`enabled` 为布尔。

**不声称任何路由已被投递验证**：本构建不发起 webhook 请求、不发邮件、不发 syslog。
`destination` 只做长度校验，不解析 URL/邮箱/host:port，也不做可达性探测——
那需要真实外部服务，且会把「存了一条定义」误报成「告警能发出去」。

被否决：创建一个虚假的投递器并返回「已送达」。那会让运维以为告警链路可用，
而实际什么都没发出去。

## 影响

- 新增控制面迁移 `063_notification_routes.sql`。
- 五个 handler 挂在 v2 组内，走标准权限/审计/幂等路径。
- 文档与测试明确：API 可用 ≠ 投递可用。

## 验证方式

真实 HTTP 测试覆盖 CRUD 与 `kind` 枚举拒绝；有证据的子用例加入 M6 清单。
