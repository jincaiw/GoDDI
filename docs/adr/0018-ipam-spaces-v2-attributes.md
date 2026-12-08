# ADR-0018：ipam_spaces 的 v2 归属字段按可空列扩展，不改写既有空间语义

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`design/goddi-v3.8/contracts/openapi.yaml` `IpamSpaces`、`SPEC.md` §151、`docs/audit/IMPLEMENTATION-STATUS.md`

## 背景

`/api/v2/ipam/spaces` 的资源形状要求 `{siteId, name, vrf, id, revision, siteIds?}`。
本构建的 `ipam_spaces` 表已承载 v1 的 space 概念（name/description/lifecycle），
但**没有站点归属、VRF 或修订号**，所以 v2 端点此前返回 404。

SPEC §151 明确规定：network_space UUID 是**唯一占用域**；站点改名/迁移不得改变该 ID；
不可用站点名或 VRF 显示名拼接生成新占用域。也就是说 `id` 的语义**不能**被改写为
由 siteId/vrf 派生。

## 决策

1. 在 `ipam_spaces` 上增加**可空** `site_id`、`vrf`、`revision` 列。
   - 旧行保持 NULL，v2 读路径对 NULL 的行**不编造** siteId/vrf，而是跳过并在测试中记录。
   - `revision` 默认 1，与 v2 契约的 `^(0|[1-9][0-9]{0,18})$` 一致。
2. `siteIds`（显式站点集合）用独立关联表 `ipam_space_sites` 存储，
   主键空间 ID、站点 ID，保证 `uniqueItems`。
3. **`id` 继续由 UUID v4 生成，绝不从 siteId/vrf 拼接**——那会违反 §151 的占用域稳定性。
4. `vrf` 是不透明字符串（契约 maxLength 4096），不解析、不推断 RD 格式。
5. 写入时要求 `siteId` 是 UUID、`name` 非空、`vrf` 非空；`siteIds` 若给出必须包含 `siteId`
   （契约称其为 "including primary siteId"），否则拒绝。

## 影响

- 新增控制面迁移 059；既有 v1 space manager 不读新列，行为不变。
- v2 handler 只读/写新列；对 NULL 旧行不返回编造值。
- 五个操作（list/create/get/patch/delete）按契约实现，PATCH 递增 revision。

## 验证方式

真实 HTTP 测试覆盖 CRUD，并断言：改 `name`/`vrf` 不改变 `id`；`siteIds` 不含主 `siteId`
被拒绝。有证据的子用例加入 M6 证据清单。
