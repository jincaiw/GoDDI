# ADR-0024：草案内创建先查幂等命令，再判 CAS

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`SPEC.md` §211；`design/goddi-v3.8/contracts/operation-rules.json`
  `idempotency`；`internal/api/v2handler/draft_create_in.go`、`draft_write.go`

## 背景

草案内资源创建（`POST /dns/zones` 等）此前只校验了 Idempotency-Key 的格式，
既不记录也不查询命令。复现（真实 HTTP）：同一 key 与相同输入重试，第二次返回
**412**，因为第一次创建已推进了草案版本，而重试携带的是调用方在首次请求前读到的
旧 CAS。

这违反 SPEC §211 的检查顺序：`lookup_existing_command` 必须在
`cas_for_new_command` 之前。一个已成功但响应丢失的命令被当成版本冲突，
调用方无从知道对象其实已经创建。

## 决策

1. `CreateInDraft` 在 CAS 校验之前查询 `v2_idempotency`：同 key、同 digest 命中则
   重放首次响应（带 `Idempotency-Replayed: true`），不追加第二个元素。
2. digest 覆盖方法、query、**客户端原始请求体**、草案 id 与草案 CAS
   （`operation-rules.json` 的 `digestCovers`）。同 key 不同内容/草案/CAS → 409
   `IDEMPOTENCY_CONFLICT`。
3. digest 必须在 handler 解码请求体**之前**捕获。实现中发现：handler 先把 body
   解成结构体再调用 `CreateInDraft`，此时 `r.Body` 已耗尽，用空 body 计算 digest
   会让所有同 key 请求共用同一 digest，把不同内容误判为「成功重放」。因此新增
   `captureDraftDigest` 在每个创建 handler 入口读取原始 body、恢复流并存入 context；
   直接调用 handler 的单元测试没有中间件，回退为用构造对象的规范 JSON。

## 边界

- 幂等记录只覆盖创建语义；草案 PATCH/DELETE 仍以草案 CAS 为唯一并发控制（它们不
  产生新对象，重复执行本身幂等或由 CAS 拒绝）。
- 保留期与清理沿用既有 `v2_idempotency` 策略。

## 验证方式

- 单元回归 `TestCreateInDraftReplaysBeforeCAS`：同 key 同输入重放同一对象、变更集
  仍只有一个元素、不同内容同 key 返回 409。
- 真实 HTTP `TestRealHTTPM6EvidenceDraftPlanePostNegatives`：15 个创建操作的
  428 / 412 / 重放 / 409 / active 不变 / 403 全部断言。
- `go vet` 干净，`gofmt` 干净，`go test ./...` 全绿。
