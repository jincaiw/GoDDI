# ADR-0021：时区目录来自可核验的固定资产，而非猜测或宿主机

- 状态：已接受（本机实现范围内）
- 日期：2026-12-08
- 关联：`SPEC.md` §230；`design/goddi-v3.8/contracts/openapi.yaml` `TimeZoneCatalog`；
  `internal/tzcat/catalog.go`；`internal/api/v2handler/system.go`

## 背景

`GET /api/v2/system/time-zones` 此前被标记为 BLOCKED，理由是「本地没有来源给出内嵌
tzdb 的 IANA 版本，编造会让目录看起来权威而实际不是」。这个判断遗漏了工具链自带的
声明文件，也遗漏了可下载的 IANA 原始归档。

## 本地证据链（全部可复核）

1. Go 1.27.1 自带 `lib/time/update.bash`，其中 `CODE=2026c`、`DATA=2026c`，说明该
   toolchain 的 `zoneinfo.zip` 由 IANA tzdata 2026c 构建。
2. 该目录下 `lib/time/zoneinfo.zip` 与 `src/time/tzdata/zzipdata.go` 中编译进二进制的
   字节完全一致：两者均 408467 字节，sha256 均为
   `b2d18a7c8fa8142097a48c99609fb3c92db5ee98bc740294e57eab8ae9f94779`。
   因此二进制内嵌的数据就是 update.bash 所声明的版本。
3. 从 `https://data.iana.org/time-zones/releases/tzdata2026c.tar.gz` 取得原始归档，
   sha256 `e4a178a4477f3d0ea77cc31828ff72aa38feff8d61aa13e7e99e142e9d902be4`，
   其中 `version` 文件为 `2026c`，`zone.tab` 列出 418 个规范标识符。
4. 这 418 个标识符全部是第 2 步归档中的条目；加上 `UTC`（契约明确允许）共 419 个。
   测试逐一用 `time.LoadLocation` 验证它们都能从内嵌数据加载。

## 决策

`internal/tzcat` 固定保存 419 个规范标识符与版本号 `2026c`。目录是固定资产：
不从宿主机 `/usr/share/zoneinfo` 推断（其 `+VERSION` 是 2026f，和内嵌数据不同），
不依赖浏览器 tzdb，也不把 `time.LoadLocation` 的可加载性当作规范标识的充分条件——
后者还接受 `Local` 和 POSIX 字符串，而契约要求拒绝它们。

版本字符串不是编造值：它由上述工具链声明和逐字节一致的归档绑定，并写入资产注释与 ADR。

## 边界

- 目录代表**内嵌 tzdata**；若构建工具链升级，必须重新走此证据链并更新资产，
  而不是沿用旧常量。测试检查版本格式，但不替代这条人工复核。
- `PATCH /system/presentation` 尚需把这些标识符接入草案校验；本轮只交付目录读取
  与其权限/负例证据，不声称完成 PL05 的全部写入链路。

## 被否决的方案

- **读取宿主机 `/usr/share/zoneinfo/+VERSION`**：本机是 2026f，与二进制内嵌的
  2026c 不同；上报它会让目录与真正使用的数据不一致。
- **只调用 `time.LoadLocation` 判断成员资格**：会接受 `Local`、`CST`、`+08:00`
  等契约明确拒绝的值。
- **不给版本并继续 BLOCKED**：现在已有可复核的来源，继续阻塞不再诚实。

## 验证方式

- `internal/tzcat` 测试断言 419 个标识符唯一、排序、全部可从内嵌 tzdata 加载，
  并拒绝 `Local`、`CST`、`+08:00`、路径和 POSIX 表达式。
- `internal/api` 真实 HTTP 测试断言 200 响应满足 `TimeZoneCatalog` schema，
  无权限时 403 且不泄露目录内容。
