# ADR-0015: DHCPv6 R3 范围与 IPv6 拒绝断言的处置

- Status: Proposed（本地实现可先行；改变既有断言与生产放行需人工批准）
- Date: 2026-12-07
- Rules: RULE-00, RULE-01, RULE-06, RULE-08, RULE-09

## Problem

V3.8 的 M2 门禁包含四个 DHCPv6 子用例，官方 `check_evidence.py` 当前停在 `ORB-008`：

| 子用例 | 断言 |
|---|---|
| `T032` | R3 RFC9915 互通及前缀冲突测试 |
| `ORB-008` | 真实 IPv6 结果及负例正确；不宣称硬件认证 |
| `R9-011` | 区分 SLAAC 与 DHCP；实际地址前缀及 wire 一致 |
| `R11-022` | R3 实际验证；拒绝重叠/非法委派；不将 RA 默认路由伪装成 DHCPv6 |

仓库中**完全没有 DHCPv6 实现**：`internal/`、`pkg/`、`cmd/` 对 `dhcpv6|IA_NA|IA_PD|prefix_delegation|delegatedPrefixLength|iaid|duid` 的检索为零命中；`internal/dhcp/server/server.go` 只绑定 `net.ListenPacket("udp4","0.0.0.0:67")`。

同时存在三类**既有断言**与「直接启用 v6」冲突：

1. `internal/ipam/scopelink_test.go` `TestAnIPv6SubnetHasNoDHCPPlan`
2. `internal/api/handler/dhcp_scope_plan_test.go` `TestAPlanForAnIPv6SubnetIsARefusal`
3. `internal/dhcp/lease/utilization_test.go` 中 ipv6 pool 期望容量为 0

并且 `tools/v38/v38accept/m2.py` 已把 `T040::main` 绑定到 `TestAPlanForAnIPv6SubnetIsARefusal`。

AGENTS.md §5 与 SPEC §8 明确规定**不得通过删除/跳过测试来"变绿"**，也不得擅自改写既有断言。

## Evidence（真实，可复现）

- 环境能力已实测（子代理在本机 OrbStack 上验证后已清理全部资源）：
  - 隔离 netns + veth + 私有 bridge 上，标准端口 546/547 的 IPv6 多播可达，SOLICIT 到达绑定 `[::]:547` 且加入 `ff02::1:2` 的服务端，ADVERTISE/REPLY 回到 546。
  - 真实独立 Linux 客户端 busybox 1.37.0 `udhcpc6` 发出真实 SOLICIT，携带 Elapsed-Time(8)、IA_NA(3)、IA_PD(25)、ORO(6)、Client-FQDN(39)、Client-ID(1)。
  - 真实 `radvd` 2.21 在 router netns 产生 SLAAC 地址（`proto kernel_ra`）与 RA 默认路由；netns 内 `mount -t proc` 后可关闭 `accept_ra/autoconf`。
  - 真实 `isc-dhcp-relay 4.4.3-P1` 提供 `dhcrelay -6`；`tcpdump` 可用。
  - 未使用宿主网络、macvlan，未改宿主网卡。
- 依赖无需新增：`go.mod` 已直接依赖 `github.com/insomniacslk/dhcp`，其模块缓存内含完整 `dhcpv6` 树（消息编解码、IA_NA/IA_PD/IAPREFIX、Status-Code、DUID、`server6`）。
- 该库仍带 RFC 8415 时代的 IA_TA 与 `StatusUseMulticast`，**RFC 9915 已废弃**，实现时不得发出。

## Decision

### 1. R3 本地范围（只做这些，不多做）

实现并验证：IA_NA、IA_PD、relay、renew/Rebind、stateless Information-request（Reply 不带租约、不带租期）、前缀冲突负例。

**明确不做、也不得由这四个子用例的通过而暗示**：

- Rapid Commit、Reconfigure
- v6 HA
- DDNS AAAA 自动注册
- RFC 8156 wire 兼容（除非另行实现并验证）
- 任何默认网关/路由选项——DHCPv6 不配置默认路由，RA/SLAAC 与之明确不同

### 2. 处置既有 IPv6 拒绝断言：不改写、不删除

`UsableHostRange` 继续是 **IPv4 scope plan** 的作者，保持对 v6 拒绝；`TestAnIPv6SubnetHasNoDHCPPlan` 与 `TestAPlanForAnIPv6SubnetIsARefusal` 的断言**保持不变**，因此 `T040::main` 的现有绑定继续成立。

IPv6 池作为**独立资源**存在（`kind=address` → IA_NA，`kind=prefix_delegation` → IA_PD），不经过 IPv4 scope plan 路径。

> 若日后要把 v6 纳入统一 scope plan，那是**人工 ADR 决策**，不是本轮可以自行改写的事。

### 3. 生产默认关闭

v6 池与 v6 服务端在生产环境默认关闭，仅在显式隔离实验开关下启用；R3 未放行前不得在生产启用 v6 池（SPEC §3.2 L134）。

### 4. 承诺模型必须如实声明

SPEC L108/L130 要求任何发出承诺的 Reply 之前，**逐 IA 原子持久化承诺与区间 hold**。当前生产代码**没有** hold/ack-attempt 实现（只有 `contracts/hold-reference.sql` 参考与 `tools/v38/poc/hold` 验证）。

因此：在生产 hold 模型落地前，v6 路径若只基于普通租约行实现，必须**显式声明这是较弱的承诺模型**，不得声称满足 SPEC 的 hold 语义。

### 5. 仍需人工决策、不得自行实施的三项

1. **v6 relay 的接口 ID / link-address 匹配细节**——SPEC L133 明确「在 R3 wire ADR 定稿」，尚欠 ADR。
2. **`dhcp_reservations.mac_address` 全局 UNIQUE** 与 `R11-020`「不以 MAC 全局唯一」冲突；v6 身份是 DUID+IAID，需要 `identity_type`/`client_key`，与该未决问题直接相关。
3. **`lease_store=wal` 与 `MemoryIndex` 当前拒绝非 IPv4 地址**——要么扩展，要么声明 v6 与 WAL（因而是 H2 形态）不兼容。

## Consequences

- `ORB-008`/`T032`/`R9-011`/`R11-022` 在上述范围内可真实实现并在隔离 netns 中取证。
- 既有 IPv6 拒绝断言与 `T040` 绑定不受影响。
- 生产默认不变：不新增任何默认开启的 v6 行为。
- 本 ADR 不构成生产放行，也不改变任何受保护门禁。

## Rollback

本 ADR 只新增文档与独立的 v6 校验模型，不改动既有行为。回滚 = 移除新增包与迁移；既有断言与 v4 路径原样保留。
