# ADR-0023：非草案变异使用资源强 ETag（If-Match）CAS

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`SPEC.md` §70；`design/goddi-v3.8/contracts/operation-rules.json`
  `resourceCas`；`internal/api/v2contract/contract.go`；
  `internal/api/v2handler/assets.go`、`notification_routes.go`

## 背景

`openapi.yaml` 对 `/ipam/assets/{id}` 与 `/system/notification-routes/{id}` 的
PATCH/DELETE 声明 `x-config-plane` 为空（非草案），并要求资源级 `If-Match`，
`operation-rules.json` 的 `resourceCas` 规定其格式为 `"r:<positive-int64>"`，且
`weakOrWildcardAllowed: false`。但实现把这两类路由挂在了草案中间件上，既要求
`X-Draft-Id`，又完全不读 `If-Match`。后果：

- 一个按契约发送 `If-Match: "r:<rev>"` 的客户端会被 `DRAFT_REQUIRED` 拒绝；
- 两个并发写者会静默互相覆盖，因为没有任何一致性前置条件被检查。

## 决策

1. 新增 `v2contract.ParseResourceIfMatch`：解析并要求 `"r:<rev>"` 强 ETag；
   缺失或格式非法返回 428 `PRECONDITION_REQUIRED`。
2. `assets` 与 `notification-routes` 的 PATCH/DELETE 在比较当前 revision 后应用或
   拒绝：不匹配返回 412 `CAS_MISMATCH`。
3. 从这两类路由上移除 `DraftMutation` 中间件——它们不是草案平面，要求草案头是错的。

## 边界

- 强 ETag 不接受 `*` 或弱验证器：`*` 会让写操作跳过并发检查。
- 该 CAS 只保护单行并发，不替代草案的 validate/publish 流程；这两类资源本就不在
  草案平面。

## 验证方式

- 单元测试断言 428/412/200 三态，PATCH 与 DELETE 各一组。
- 真实 HTTP 证据断言正例（匹配 If-Match 生效、revision 推进、审计行增加）与
  负例（428/412/403），并验证删除后行确实消失。
- `go vet` 干净，`gofmt` 干净，`go test ./...` 全绿。
