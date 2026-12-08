# ADR-0017：按契约实现 dhcp_classes 的 CRUD，不臆造 matchExpression 语义

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`design/goddi-v3.8/contracts/openapi.yaml` `DhcpClasses` / `DhcpClassesWrite`、`docs/audit/IMPLEMENTATION-STATUS.md`

## 背景

`/api/v2/dhcp/classes` 的契约定义了五个操作（list/create/get/patch/delete）和一个资源形状：

```
{ id, name, matchExpression, priority, revision }
```

契约对 `matchExpression` 只规定「字符串，最长 4096」，**没有定义其语法**，也没有规定 class 如何参与 DHCP 选项决策。本构建此前没有 `dhcp_classes` 表或 handler，因此这些操作返回 404。

## 决策

**按契约实现这五个操作的持久化 CRUD**，包括 CAS/版本/审计/分页等所有 v2 公共语义；`matchExpression` 作为**不透明字符串**存储与回显，由服务端做长度与类型验证，但不解析、不执行、不参与选项优先级决策。

理由：

1. **契约要求的就是 CRUD**。把「未来如何求值」当作「现在能否存储」的前提，是把一个未声明的需求强加给契约。
2. **不臆造语法**。定义一个自创的表达式语言并声称它决定 DHCP 行为，等于猜测协议——这违反 §5 的「不猜测」红线。本 ADR 明确该字段在此版本**没有决策语义**。
3. **CRUD 本身有独立价值**：客户端可以保存、检索、审计 class 定义，为后续求值实现提供数据基础。

明确的非目标：

- 不把 class 接入 `optioncodec` 的 `LevelClientClass` 决策路径。那需要设计方定义匹配输入（option 82？MAC？）与表达式语法，超出本决策范围。
- 不声称「client class 功能已可用」。API 可用 ≠ 行为可用；文档与测试必须说明这一点。

## 影响

- 新增控制面迁移，建立 `dhcp_classes` 表：`id`、`name`、`match_expression`、`priority`、`revision`，带唯一名约束。
- 新增五个 v2 handler，挂载在 **v2 路由组**内（否则 `TestEveryRegisteredAPIRouteIsDocumentedInOpenAPI` 会正确拒绝）。
- 写操作遵循草案语义：资源 POST 追加到草案，PATCH 走草案 CAS。
- `matchExpression` 为空被拒绝——一个不表达匹配的 class 定义没有意义，虽然契约只规定长度；这是写入时的合理约束，不改变读契约。

## 验证方式

真实 HTTP 测试覆盖 list/create/get/patch/delete 的契约流程，并把有证据的子用例加入 M6 证据清单。测试同时断言：**没有声称 class 参与 DHCP 选项决策**。
