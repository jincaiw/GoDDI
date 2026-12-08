# ADR-0022：全局显示设置走草案写入并经发布生效

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`SPEC.md` §230；`design/goddi-v3.8/contracts/openapi.yaml`
  `PresentationSettingsPatch`；`internal/configver/adapters_presentation.go`；
  `internal/api/v2handler/system.go`

## 背景

`PATCH /api/v2/system/presentation` 在契约中声明 `x-config-plane: draft-write`，
且要求 `X-Draft-Id` + `X-Draft-If-Match`。此前该操作完全没有实现，因此
`patchPresentationSettings` 的正反子用例无法认领。若把 locale/timeZone 直接写进
`system_settings`，一个未经草案、验证、发布请求就会改变所有管理员的默认显示设置，
与 `SPEC.md` §230「全局草案发布」相反。

## 决策

1. 新增 configver 资源类型 `presentation`，其唯一实例 id 为 `global`。
2. `PatchPresentation` 按草案 CAS 编辑该实例的内容：locale 为 `zh-CN`/`en-US`，
   timeZone 必须是 `internal/tzcat` 中来自内嵌 IANA tzdb 的规范标识符；
   拒绝 `Local`、`CST`、`+08:00`、路径和 POSIX 表达式。省略字段保持原值。
3. 新增 `PresentationAdapter`，在 `Validate` 中重复这两项契约约束——因为是发布前
   的最后一道门；`Apply` 在调用方的事务内写入 `server_language` 与
   `server_timezone`，使修订行与设置写入原子提交。
4. 发布仍是异步的：202 只表示命令被持久接受，配置在 outbox 应用后才生效。测试真实
   排空 outbox，再断言 active 值改变；发布前 active 保持不变。

## 过程中复现并修复的真实缺陷

`PresentationAdapter.Exists` 最初通过 `system.Manager.GetSetting` 查询。发布时
`Exists` 在持有写事务的状态下被调用，而 SQLite 连接池被限制为单连接；第二次查询
在该连接上等待事务释放，事务又在等查询结果，形成死锁（测试超时 600 秒后才显现）。
已改为使用 configver 传入的 `Queryer`（即同一 `*sql.Tx`）查询 `system_settings`。
这与 ADR-0016 的约束一致：事务中的所有语句必须经由同一个 tx。

## 验证方式

- adapter 单测覆盖合法 locale/zone 与全部非法形式，以及 `Exists` 只接受 `global`。
- handler 单测断言 400/412、非法 zone/locale 被拒、active 在草稿阶段不变。
- 真实 HTTP 端到端断言：428/412/400、发布前 active 不变、validate → publish →
  `DrainOutbox` 后 active 变为 `en-US`/`UTC`、DHCP 租约数量不变。
- `go vet ./...` 干净，`gofmt -l` 干净，`go test ./...` **5035 通过 / 0 失败**。
