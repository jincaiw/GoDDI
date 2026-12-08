# ADR-0020：受管资源的草案平面是唯一写入路径，PATCH 返回资源而非草案

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`SPEC.md` §70、§209；`design/goddi-v3.8/contracts/openapi.yaml`；
  `internal/api/v2handler/draft_patch.go`、`draft_delete_in.go`；
  `docs/audit/IMPLEMENTATION-STATUS.md`

## 背景

对既有实现做契约对照时发现三个真实缺陷：

1. `dhcp_classes`、`ipam_sites`、`ipam_spaces`、`ipam_vlans` 的 POST/PATCH/DELETE
   在 `openapi.yaml` 中声明 `x-config-plane: draft-write`，且 `X-Draft-Id` 与
   `X-Draft-If-Match` 为必填；SPEC §70 也点名这四类资源必须带草案 CAS。
   但实现直接 `INSERT/UPDATE/DELETE` 在线表，路由上的 POST 甚至没有挂载
   `DraftMutation`。结果是：一个没有草案、没有 CAS、没有经过 validate/publish
   的请求可以修改生产配置——这正是草案门禁要阻止的事情。
2. `PatchDraft` 对整个草案内容做 merge patch。资源 POST 把内容写成变更集数组后，
   一次 PATCH 会把数组替换成一个对象，**静默丢弃该草案里的所有其他变更**，
   并留下一个 `CreateInDraft` 与 `configver.normaliseContent` 都不再接受的结构。
3. 每个 PATCH 操作的 200 schema 都是资源本身（如 `DnsZones`、`IpamSites`），
   但 `PatchDraft` 返回的是 Draft 对象。响应因此无法通过自己的契约校验。

## 决策

1. 上述四类资源的 POST/PATCH/DELETE 一律走草案平面：POST 用 `CreateInDraft`
   追加变更元素，PATCH 用 `PatchDraft` 修改该元素，DELETE 用新增的
   `DeleteInDraft` 从草案中移除该变更。路由的 POST 与 DELETE 也挂载
   `DraftMutation`，使 400/428 在边界处强制执行。
2. DELETE 在草案平面中的语义是**移除待发布变更**，而不是删除在线资源。
   契约没有为变更集定义「删除」标记，自造一个标记再猜测 configver 应该如何
   发布它，等于臆造协议。移除待发布变更是 POST 追加的逆操作，是明确的草案
   编辑，且不会让任何未经验证的数据进入数据面。
3. PATCH 先校验 CAS（过期→412），再解释请求体；否则过期 token 会因内容问题
   返回 400，掩盖真正的并发冲突。
4. PATCH 的响应体返回被修改的**资源元素**，草案版本只通过 `X-Draft-ETag`
   回传。这与契约的 200 schema 一致。
5. 变更集中找不到目标资源时拒绝 PATCH/DELETE，不去猜测调用方指的是哪个元素。

## 影响

- 四类资源的在线表现在只由已有 v1 路径与 `configver` 适配器写入；v2 对它们的
  写操作不会再绕过发布门禁。
- `dhcp_class`、`ipam_site`、`ipam_space`、`ipam_vlan` 尚无 configver 适配器，
  因此这些草案可以编辑、验证，但发布会被明确拒绝。这与 `dhcp_reservation`
  的既有做法一致：能编辑草稿不等于能到达数据面，不声称超出已验证范围的能力。
- PATCH 响应形状改变；此前依赖 Draft 对象的调用方需要改用 `X-Draft-ETag`。

## 被否决的方案

- **保留在线直写**：违反冻结契约和 SPEC §70，且允许绕过 validate/publish，
  对安全边界不可接受。
- **为「删除」自造变更集标记并让 configver 解释**：契约未定义该语义，属于
  对协议与迁移的猜测。
- **返回 Draft 并修改契约 schema**：设计包冻结且 `designSha256` 已绑定，
  不得为迁就实现改契约。

## 验证方式

- 单元与真实 HTTP 测试断言：无草案被 400 拒绝、过期 CAS 为 412、PATCH 保留
  未提及字段、PATCH/DELETE 不改变在线表、变更集数组形状保持、PATCH 响应体是
  资源而不是 Draft。
- `go vet ./...`、`gofmt -l` 干净，`go test ./...` 全绿。
