# ADR-0016：草案内容的形状由 configver adapter 适配，而非由 v2 契约改写

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`internal/api/v2handler/scopes.go`、`internal/configver/adapters_dhcp.go`、`docs/audit/IMPLEMENTATION-STATUS.md` §1fm

## 背景

V3.8 的 `/api/v2` 把资源写入拆成「草案变更 → 验证 → 发布」。草案内容是变更集数组，
每个元素是该资源的一次变更。发布时 `configver` 的 adapter 读取草案内容并写入控制面。

实现后发现一处端到端断裂：

| 环节 | 字段形状 |
|---|---|
| `CreateDHCPScope` 写入草案 | `subnetId`、`leaseSeconds`、`enabled`、`revision`（v2 契约的 camelCase 形状） |
| `configver` 的 `DHCPScopeAdapter` 读取 | `subnet`、`start_ip`、`end_ip`、`lease_time`（snake_case） |

于是**经 v2 API 创建的 scope 草案无法发布**：adapter 以「start_ip and end_ip are required」拒绝。
`CreateInDraft` 的契约要求草案内容是数组，v2 handler 只能写 v2 形状；而 adapter 只认自己的形状。

## 决策

**由 `configver` adapter 承担形状适配**，即 adapter 在解析时接受 v2 契约字段，并映射到它内部的存储形状。

理由：

1. **adapter 是边界层**。它的职责就是把外部表示转换成控制面表示。让它要求调用方先改成自己的私有形状，等于把适配责任推给了每个调用方。
2. **v2 契约是外部承诺**。`openapi.yaml` 定义的 `DhcpScopes` 是 camelCase，这是对客户端公开的形状。为了内部实现去改外部契约，是让契约服从实现。
3. **改动局部且可回滚**。只改 adapter 的解析与校验，草案存储、发布事务、审计路径都不动。
4. **v1 路径不受影响**。v1 不走草案，adapter 的兼容映射对它是透明的。

被否决的方案：

- **让 v2 handler 写 snake_case 到草案**：会污染草案内容，使 `GET /api/v2/config/drafts/{id}` 返回与
  `DhcpScopes` 契约不一致的元素，客户端无法用同一形状读回自己写入的东西。
- **改 openapi.yaml**：契约是冻结的设计输入（`designSha256` 已绑定），agent 不得为迁就实现改契约。

## 影响

- `DHCPScopeAdapter` 需要同时接受两种字段名：v2 的 `subnetId`/`leaseSeconds`，以及既有的
  `subnet`/`start_ip`/`end_ip`/`lease_time`。当两者同时出现时，以显式给出者为准。
- `subnetId` 是 IPAM 子网的 UUID，不是 CIDR。adapter 需要把它解析成 CIDR 才能写入 `dhcp_scopes.subnet`。
  这一步必须查 `ipam_subnets`，不能猜。
- 若 `subnetId` 指向不存在的子网，adapter 必须拒绝发布，而不是写入一个无法使用的 scope。

## 未决

本 ADR 只覆盖 DHCP scope。`dns_zone`、`ipam_subnet`、`dns_records` 三个 adapter 是否有同样的
形状不匹配，需要各自验证后单独记录；不做「应该都一样」的推断。

## 验证方式

发布链路的真实 HTTP 测试：创建草案 → 经资源 POST 填充 → 验证 → 发布 → 读回 revision。
在该测试通过前，`postConfigPublish::positive` 保持 BLOCKED_LOCAL。
