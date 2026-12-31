# 配置键参考（补齐 `config.yaml` 未列出的可选项）

> `config.yaml` 只列出常用键。下表补充可选配置、环境覆盖及其生效条件。
> `test/browser/docs.cjs` 核对字段名、覆盖表和交接页计数。加载器通过 `KnownFields(true)` 检查 YAML 层级和未知键。

## 1. 生效中的可选项（可直接使用）

| 键路径 | 类型 / 默认 | 环境变量 | 说明 |
|---|---|---|---|
| `dns.dnssec.trust_anchors` | 字符串列表，默认空 | `GODDI_DNS_DNSSEC_TRUST_ANCHORS` | 每项按「区域、键标签、算法号、Base64 公钥」顺序用竖线分隔。格式错误会使 DNS 初始化失败。区域签名和递归验证分别配置，锚点只代表相应覆盖范围。 |
| `dns.allow_private_upstream` | bool / `true` | `GODDI_DNS_ALLOW_PRIVATE_UPSTREAM` | 允许上游转发器与诊断查询指向 loopback/私网/链路本地；面向公网部署应设 `false` 以关闭剩余 SSRF 面 |
| `dns.rate_limit.enabled` | bool / `false` | `GODDI_DNS_RATE_LIMIT_ENABLED` | DNS 查询/响应限速总开关 |
| `dns.rate_limit.client_qps` | int / `0` | `GODDI_DNS_RATE_LIMIT_CLIENT_QPS` | 单客户端持续查询上限，`0` = 不限 |
| `dns.rate_limit.client_burst` | int / `0` | — | 单客户端令牌桶容量，`0` 时取 `client_qps` |
| `dns.rate_limit.rrl_threshold` | int / `0` | `GODDI_DNS_RATE_LIMIT_RRL_THRESHOLD` | 全客户端相同响应每秒阈值，`0` = 关闭响应限速 |
| `dns.dynamic_update.enabled` | bool / `false` | — | RFC 2136 动态更新开关 |
| `dns.dynamic_update.tsig_keys` | map[string]string / `{}` | — | TSIG 密钥名 → base64 共享密钥；仅接受已登记密钥签名的 UPDATE，未配置则 fail-closed |
| `security.login_rate_window_seconds` | int / `60` | — | 登录锁定窗口（秒），`0` 时用默认 900s |
| `server.tls.client_ca_file` | string / 空 | — | 开启 mTLS：要求客户端证书由该 CA 签发；浏览器部署无客户端证书时启用会锁死所有运维，默认关闭。设置时要求 `server.tls.enabled=true` |
| `dns.listeners.*.address` / `enabled` / `cert_file` / `key_file` | — | — | DoT/DoH/DoQ 监听器配置，样例中已有部分；省略时使用默认值 |
| `dataplane.lease_dsn` / `zone_dsn` | string / 空 | — | 空时落在 `<server.data_dir>/leases.db` 与 `dnsdata.db` |
| `dhcp.lease_store` | `sqlite`/`wal`，示例选用 `wal`，未配置时为 `sqlite` | `GODDI_DHCP_LEASE_STORE` | DHCP 租约热路径存储：`wal` 用事件溯源 `WALLeaseStore`（WAL 持久 + 异步 SQLite 投影 + facts 由 WAL 派生）；设 `sqlite` 回退同步 `*lease.Manager`。HA 下应保持 primary=wal、standby 随 `standsAside` 不装配 |
| `dhcp.lease_wal_path` | string / 空（=`<server.data_dir>/leases.wal`） | `GODDI_DHCP_LEASE_WAL_PATH` | `lease_store=wal` 时的 WAL 文件路径 |
| `dhcp.require_ipam_projection` | bool / `false` | `GODDI_DHCP_REQUIRE_IPAM_PROJECTION` | D-09：为 true 时 DHCP 分配前要求 scope 子网在本地 `ipam_subnets` 投影中存在，否则拒绝（fail-closed）；默认 false 仅以缺口检测/就绪信号提示 |
| `dhcp.facts_hash_chain_enabled` | bool / `false` | `GODDI_DHCP_FACTS_HASH_CHAIN_ENABLED` | D-03：为 true 时 DHCP 事实 outbox 在生产侧打哈希链戳（epoch/prev/payload/tip）；默认 false（写入不带链字段，行为不变） |
| `server.expose_openapi` | bool / `false` | `GODDI_SERVER_EXPOSE_OPENAPI` | 是否公开 `/api/v1/openapi.json` |
| `metrics.enabled` / `metrics.path` | bool / string | — | Prometheus 端点开关与路径 |
| `env` | string / 空（=development） | — | 仅精确值 `production` 会收紧行为（CORS loopback 放宽、从 JWT 派生加密键等变为启动错误） |
| `edition` | string | — | 版本/发行版标识，由 `ValidateEdition` 校验 |
| `license.public_key` | string / 空 | `GODDI_LICENSE_PUBLIC_KEY` | base64 Ed25519 公钥；设置后启用离线许可证校验，空 = 不启用。密钥格式在启动时校验，错误即拒绝启动 |
| `license.file` | string / `license.json` | `GODDI_LICENSE_FILE` | 安装的许可证文件路径；启动时读取一次，替换后重启生效 |
| `license.clock_tolerance_seconds` | int / `3600` | `GODDI_LICENSE_CLOCK_TOLERANCE_SECONDS` | 允许时钟回拨的容忍秒数，吸收 NTP 校正；超出即视为篡改。负值启动报错 |
| `cluster_coord.enabled` | bool / `false` | `GODDI_CLUSTER_COORD_ENABLED` | ADR-0005 发布协调器总开关。关闭时配置发布行为与之前完全一致；开启后每次发布先校验 epoch，被取代的 leader 与少数分区无法写入 |
| `cluster_coord.node_id` | string / 空 | `GODDI_CLUSTER_COORD_NODE_ID` | 本节点在成员表中的标识，必须出现在 `members` 中 |
| `cluster_coord.members` | string / 空 | `GODDI_CLUSTER_COORD_MEMBERS` | 固定投票成员，逗号分隔，形如 `node-a,node-b,witness:witness`。重复、空项、未知角色启动即报错 |
| `cluster_coord.election_timeout_seconds` | int / `10` | `GODDI_CLUSTER_COORD_ELECTION_TIMEOUT_SECONDS` | 无 leader 多久后开始选举；也是 leader 无多数应答后停止授权的租约上限 |
| `cluster_coord.heartbeat_interval_seconds` | int / `2` | `GODDI_CLUSTER_COORD_HEARTBEAT_INTERVAL_SECONDS` | leader 续租间隔 |
| `cluster_coord.peers` | 字符串，默认空 | `GODDI_CLUSTER_COORD_PEERS` | 多成员时指定各对端的节点 ID 和基础 URL，使用逗号分隔 `id=URL` 对。 |
| `cluster_coord.peer_token` | 字符串，默认空 | `GODDI_CLUSTER_COORD_PEER_TOKEN` | 对端验证共享密钥，仅通过受保护环境注入。 |

### 地址池和租约归属

有效租约只包含当前仍在有效期的活跃绑定。到期尚未清理的绑定仍占用池容量，直至地址分配器释放。无法解析到期时间时，相关地址继续受保护，统计标为未知。旧库中带数字时区的 Go 时间字符串按其偏移量读取，新复制的数据使用 RFC 3339 UTC 时间。

地址池总量按起止地址计算。范围内的网络地址、广播地址、保留、围栏和未释放绑定按 IP 去重后计入不可动态分配的占用。IPv4 的 /31 和 /32 不额外排除首尾地址。SQLite 和 WAL 分配器采用同一边界规则。

租约转保留、CSV 导入保留和作用域草案直接影响核对要求本机拥有同步 SQLite 租约库。控制面副本和 WAL 异步投影只提供观察数据。导入要求同一作用域在控制面和租约服务都已启用，且网段和起止地址一致。切换存储方式前应先核对现有租约、持久化和复制状态。

### 本地地址池告警

提供 DHCPv4 服务的节点每 30 秒采样一次。以下两项由 `serve` 直接读取，独立于第 6 节的 YAML 覆盖表。

- `GODDI_DHCP_LOW_FREE` 默认为 3，范围 1 到 2147483647。剩余可分配地址数严格低于该值时开始计时。
- `GODDI_DHCP_LOW_SECONDS` 默认为 300，范围 0 到 86400 秒。设为 0 时首次低余量采样即触发。采样中断会重置待触发计时，已有事件必须等到有效恢复样本才结束。

按作用域记录触发和恢复时间。`docs/prometheus-alerts.yml` 的 `GoDDIDHCPScopeLowFree` 对持久事件再确认 1 分钟。建议在 Alertmanager 按 `alertname`、`instance`、`scope` 分组，并开启恢复通知。投递结果需要外部回执。

### IPv6 实验环境

`dhcp_v6.enabled` 默认关闭。仅在隔离网络使用，角色须为 `all` 或 `dhcp`，指定 `dhcp.lease_store: sqlite`、`dhcp_v6.lab_only: true` 和非空 `dhcp_v6.interfaces`。配置 WAL 时会拒绝启动该监听器。直连请求需要可唯一确定的作用域和不重叠的池。`dhcp_v6.trusted_relay_link_cidrs` 仅声明中继链路范围，当前启动路径不据此信任中继来源。中继部署、自动 AAAA 更新、RA、路由发布和 HA 需另行验证。

每个租约库首次启动实验监听器时生成独立的 DUID-UUID，保存在 `dataplane_meta` 的 `dhcpv6_server_uuid`。同库重启沿用原标识。已存标识损坏时启动失败。恢复现有服务需保留这个标识，独立部署应使用独立租约库。

即使不启用监听器，也可从 IPAM 的子网页查看前缀树。控制台明确区分仅扣除 IPAM 占用、另扣配置池、再扣本机在线绑定三种口径。候选子前缀只读，未采集到的绑定不能按零计算。

### 登录和组织权限

默认 `sso.enabled=false`，本地登录继续可用。开启前保留独立、已验证的本地应急管理员，不要将应急账号加入 `subjects`。用户名 `admin` 仅限本地登录。外部用户需先创建专用账号并授予最小角色，完成初始密码修改。已有 TOTP 仍需验证。启用示例中的 UUID 和身份源地址需替换为本站值。

```yaml
sso:
  enabled: true
  provider: oidc
  authority: https://identity.example.org/realms/network
  client_id: goddi
  redirect_url: https://console.example.org/api/v1/auth/oidc/callback
  scopes: openid,profile,email,groups
  auto_register: false
  subjects:
    "example-provider-subject": "64331ea3-9c05-47b1-8066-04d7c322ad4c"
  group_mapping: '{"network-readers":["020daf30-b63c-4292-877a-da3018d857d8"]}'
```

1. 通过 `GODDI_SSO_CLIENT_SECRET` 注入 `client_secret`。身份源须支持 HTTPS 发现、授权码、PKCE S256、签名 ID 令牌和 UserInfo。若填写 `discovery_url`，须等于发行者地址下的 `.well-known/openid-configuration`。默认 `scopes` 为 `openid,profile,email`，请按身份源要求申请 UserInfo 中的 `groups` 字符串数组。
2. 在身份源注册完全相同的 `redirect_url`，控制台与回调必须同源并使用 HTTPS。开始登录时使用一次性状态，浏览器通过受保护 Cookie 完成交接。授权码和令牌不得写入代理访问日志。
3. `subjects` 为不可变 `sub` 到本地用户 UUID 的一对一映射。`group_mapping` 是 JSON 字符串，按外部组名映射本地角色 UUID 数组。实际角色为外部组所允许的角色与本地直接或继承授权的交集。禁止自动注册。绑定用户不能以本地口令或个人 API 令牌回退。
4. 在用户页查看权限预览并检查 DNS 区域限制。预览不修改授权。IPAM、DHCP 仍按模块授权。每次认证请求会重新核对本地角色和上游 UserInfo。组映射消失、本地授权全部撤销或身份源失联时拒绝访问。上游凭据仅保存在本机内存，最长 30 分钟，到期或重启需重新登录。旧 `/sso` 管理接口继续返回 501。

## 2. `dhcp_ha.*`（**生效中，但仅隔离验证**）

`dhcp_ha` 在 round 125 的隔离双进程安全模式验证中使用；**真实跨主机 HA / 分区 / 断电验收仍为 B8.5 外部项**。

| 键 | 类型 / 默认 | 环境变量 | 说明 |
|---|---|---|---|
| `dhcp_ha.enabled` | bool / `false` | `GODDI_DHCP_HA_ENABLED` | HA 总开关 |
| `dhcp_ha.node_id` | string / 空 | `GODDI_DHCP_HA_NODE_ID` | 节点标识，成对节点必须不同 |
| `dhcp_ha.role` | `primary` / `standby`，默认 `primary` | `GODDI_DHCP_HA_ROLE` | standby 纯镜像、不服务客户端；不自动 promote |
| `dhcp_ha.listen_addr` | string / `0.0.0.0:647` | `GODDI_DHCP_HA_LISTEN_ADDR` | primary 监听地址；standby 不绑定 |
| `dhcp_ha.peer_address` | string / 空 | `GODDI_DHCP_HA_PEER_ADDRESS` | standby 侧填 primary 地址；必须含主机名 |
| `dhcp_ha.peer_token` | string / 空（≥16 字符） | `GODDI_DHCP_HA_PEER_TOKEN` | 共享密钥，建议只从环境注入 |
| `dhcp_ha.confirm_timeout` | duration / `2s` | `GODDI_DHCP_HA_CONFIRM_TIMEOUT` | 绑定等待第二副本确认的上限 |
| `dhcp_ha.heartbeat_interval` | duration / `1s` | `GODDI_DHCP_HA_HEARTBEAT_INTERVAL` | 空闲时的心跳间隔 |
| `dhcp_ha.peer_stale_after` | duration / `5s` | `GODDI_DHCP_HA_PEER_STALE_AFTER` | 静默多久后节点退出可承诺状态；必须大于 `confirm_timeout` 与 `heartbeat_interval` |
| `dhcp_ha.tls_cert_file` | string / 空 | `GODDI_DHCP_HA_TLS_CERT_FILE` | 设置后复制通道启用 mTLS：本节点证书（CN=node_id）。三项 TLS 文件必须同时提供 |
| `dhcp_ha.tls_key_file` | string / 空 | `GODDI_DHCP_HA_TLS_KEY_FILE` | 证书私钥；仅从受限文件/环境注入 |
| `dhcp_ha.tls_ca_file` | string / 空 | `GODDI_DHCP_HA_TLS_CA_FILE` | 校验对端证书的根 CA |
| `dhcp_ha.tls_server_name` | string / 空 | `GODDI_DHCP_HA_TLS_SERVER_NAME` | dial 侧校验的对端名称；空则取 peer_address 主机名 |
| `dhcp_ha.listen_addr_backup` | string / 空 | `GODDI_DHCP_HA_LISTEN_ADDR_BACKUP` | 第二条心跳链路（第二根网线）上 primary 的监听地址；primary 同时监听两条，单线故障不影响对端存活判定 |
| `dhcp_ha.peer_address_backup` | string / 空 | `GODDI_DHCP_HA_PEER_ADDRESS_BACKUP` | standby 侧的第二条对端路径；任一链路可达即视为对端存活 |
| `dhcp_ha.priority` | int / `0` | `GODDI_DHCP_HA_PRIORITY` | 仅用于自动提升的优先级比较，数值大者优先；不影响健康主节点 |
| `dhcp_ha.preempt` | bool / `false` | `GODDI_DHCP_HA_PREEMPT` | 重新加入的高优先级节点是否抢回主；默认 false，避免抖动导致接管风暴 |
| `dhcp_ha.auto_failover` | bool / `false` | `GODDI_DHCP_HA_AUTO_FAILOVER` | **默认关闭**。开启后备节点在**所有链路**连续失联达阈值窗口且自身优先级更高时自我提升；提升持久化（epoch+1）并在下次启动生效，需 supervisor 重启进程。关闭时保持 ADR-0003/ADR-0010 的 fail-closed（备节点永不自我提升） |
| `dhcp_ha.auto_failover_windows` | int / `0`（默认 3） | `GODDI_DHCP_HA_AUTO_FAILOVER_WINDOWS` | 连续失败窗口阈值；0 表示内置默认 3 |

## 3. 保留占位（**配置可被解析，但功能未实现 / 501**）

通用集群管理和应用运行时仍保留 501 接口。配置复制有独立启用条件。登录使用上文的 OIDC 入口。

| 段落 | 键 | 默认 | 说明 |
|---|---|---|---|
| `cluster` | `enabled`, `node_name`, `node_role`, `bind_addr`, `peers`, `sync_interval` | `enabled=false`, `node_role=primary`, `bind_addr=:7946`, `sync_interval=30` | 多节点**协调**（选主/quorum/fencing）保留结构，`/cluster` 仍 501；`internal/cluster.ProtocolModel` 仅进程内模型 |
| `cluster.config_replication*` | `config_replication`, `config_replication_source`, `config_replication_token`, `config_replication_interval` | 全 `false`/空/`5` | **已实现（ADR-0013 路线 A）**：非 author 节点周期拉取 author 配置快照并应用，使备端提升后可直接服务。单作者由 `config_author` 固定，故为单向只读复制，非协调器。默认关闭 |
| `plugin` | `enabled`, `registry`, `auto_update` | 全 `false` / 空 | App 市场保留结构 |

## 4. 使用约定

- **严格解析**：`LoadFromYAML` 使用 `KnownFields(true)`，`config.yaml` 中出现任何没有对应 `yaml` 标签的键都会加载失败（已有回归 `TestLoadFromYAML_RejectsUnknownFields`）。新增配置键时务必同步 `internal/config` 结构体、样例或本文。
- **环境变量优先**：`GODDI_*` 覆盖 YAML；布尔/整数解析失败会在启动时报错，不静默回退。
- **密钥不入文件**：`security.jwt_secret`、`security.encryption_key`、`dhcp_ha.peer_token`、`sso.client_secret`、`dns.dynamic_update.tsig_keys` 建议只经环境变量或密钥管理注入；`production` 环境会强制要求独立 `encryption_key`。
- **不授予权限**：以上任何配置项都不授予角色、epoch、fencing 或受保护写权限；`internal/enterprise` 的 10 个 `ErrNoAuthority` 哨兵恒关闭。

## 5. 静态校验

`test/browser/docs.cjs` 会：
1. 收集 `internal/config/*.go` 的全部 `yaml` 标签；
2. 确认 `config.yaml` 中的每个键都有对应标签（防止样例配置漂移）；
3. 确认每个**未列入 `config.yaml`** 的标签都在本文中被提及（防止新增可选键无人文档化）。

新增配置键而未更新本文时，该守卫会 FAIL。

## 6. 环境变量覆盖全表（83 项）

> `internal/config/config.go` 的 `ApplyEnvOverrides` 读取下列环境变量，列表项按逗号分隔，**环境变量优先于 YAML**。布尔/整数解析失败会在启动时报错，不静默回退。本表由 `test/browser/docs.cjs` 静态钉住：新增 `GODDI_*` 覆盖而未更新本表即 FAIL。

| 环境变量 | 类型 | 对应配置路径 |
|---|---|---|
| `GODDI_CACHE_ENABLED` | 布尔 | `cache.enabled` |
| `GODDI_CACHE_MAX_ENTRIES` | 整数 | `cache.max_entries` |
| `GODDI_CLUSTER_CONFIG_REPLICATION` | 布尔 | `cluster.config_replication` |
| `GODDI_CLUSTER_CONFIG_REPLICATION_INTERVAL` | 整数 | `cluster.config_replication_interval` |
| `GODDI_CLUSTER_CONFIG_REPLICATION_SOURCE` | 字符串 | `cluster.config_replication_source` |
| `GODDI_CLUSTER_CONFIG_REPLICATION_TOKEN` | 字符串 | `cluster.config_replication_token` |
| `GODDI_CLUSTER_COORD_ELECTION_TIMEOUT_SECONDS` | 整数 | `cluster_coord.election_timeout_seconds` |
| `GODDI_CLUSTER_COORD_ENABLED` | 布尔 | `cluster_coord.enabled` |
| `GODDI_CLUSTER_COORD_HEARTBEAT_INTERVAL_SECONDS` | 整数 | `cluster_coord.heartbeat_interval_seconds` |
| `GODDI_CLUSTER_COORD_MEMBERS` | 字符串 | `cluster_coord.members` |
| `GODDI_CLUSTER_COORD_NODE_ID` | 字符串 | `cluster_coord.node_id` |
| `GODDI_CLUSTER_COORD_PEERS` | 字符串 | `cluster_coord.peers` |
| `GODDI_CLUSTER_COORD_PEER_TOKEN` | 字符串 | `cluster_coord.peer_token` |
| `GODDI_DATABASE_DRIVER` | 字符串 | `database.driver` |
| `GODDI_DATABASE_DSN` | 字符串 | `database.dsn` |
| `GODDI_DHCP_ENABLED` | 布尔 | `dhcp.enabled` |
| `GODDI_DHCP_FACTS_HASH_CHAIN_ENABLED` | 布尔 | `dhcp.facts_hash_chain_enabled` |
| `GODDI_DHCP_HA_AUTO_FAILOVER` | 布尔 | `dhcp_ha.auto_failover` |
| `GODDI_DHCP_HA_AUTO_FAILOVER_WINDOWS` | 整数 | `dhcp_ha.auto_failover_windows` |
| `GODDI_DHCP_HA_CONFIRM_TIMEOUT` | 字符串 | `dhcp_ha.confirm_timeout` |
| `GODDI_DHCP_HA_ENABLED` | 布尔 | `dhcp_ha.enabled` |
| `GODDI_DHCP_HA_HEARTBEAT_INTERVAL` | 字符串 | `dhcp_ha.heartbeat_interval` |
| `GODDI_DHCP_HA_LISTEN_ADDR` | 字符串 | `dhcp_ha.listen_addr` |
| `GODDI_DHCP_HA_LISTEN_ADDR_BACKUP` | 字符串 | `dhcp_ha.listen_addr_backup` |
| `GODDI_DHCP_HA_NODE_ID` | 字符串 | `dhcp_ha.node_id` |
| `GODDI_DHCP_HA_PEER_ADDRESS` | 字符串 | `dhcp_ha.peer_address` |
| `GODDI_DHCP_HA_PEER_ADDRESS_BACKUP` | 字符串 | `dhcp_ha.peer_address_backup` |
| `GODDI_DHCP_HA_PEER_STALE_AFTER` | 字符串 | `dhcp_ha.peer_stale_after` |
| `GODDI_DHCP_HA_PEER_TOKEN` | 字符串 | `dhcp_ha.peer_token` |
| `GODDI_DHCP_HA_PREEMPT` | 布尔 | `dhcp_ha.preempt` |
| `GODDI_DHCP_HA_PRIORITY` | 整数 | `dhcp_ha.priority` |
| `GODDI_DHCP_HA_ROLE` | 字符串 | `dhcp_ha.role` |
| `GODDI_DHCP_HA_TLS_CA_FILE` | 字符串 | `dhcp_ha.tls_ca_file` |
| `GODDI_DHCP_HA_TLS_CERT_FILE` | 字符串 | `dhcp_ha.tls_cert_file` |
| `GODDI_DHCP_HA_TLS_KEY_FILE` | 字符串 | `dhcp_ha.tls_key_file` |
| `GODDI_DHCP_HA_TLS_SERVER_NAME` | 字符串 | `dhcp_ha.tls_server_name` |
| `GODDI_DHCP_LEASE_STORE` | 字符串 | `dhcp.lease_store` |
| `GODDI_DHCP_LEASE_WAL_PATH` | 字符串 | `dhcp.lease_wal_path` |
| `GODDI_DHCP_RENEW_OUT_OF_POOL_POLICY` | 字符串 | `dhcp.renew_out_of_pool_policy` |
| `GODDI_DHCP_REQUIRE_IPAM_PROJECTION` | 布尔 | `dhcp.require_ipam_projection` |
| `GODDI_DHCP_TRUSTED_RELAY_CIDRS` | 列表 | `dhcp.trusted_relay_cidrs` |
| `GODDI_DNS_ALLOW_PRIVATE_UPSTREAM` | 布尔 | `dns.allow_private_upstream` |
| `GODDI_DNS_DEFAULT_TTL` | 整数 | `dns.default_ttl` |
| `GODDI_DNS_DNSSEC_ENABLED` | 布尔 | `dns.dnssec.enabled` |
| `GODDI_DNS_DNSSEC_TRUST_ANCHORS` | 列表 | `dns.dnssec.trust_anchors` |
| `GODDI_DNS_DOMAIN` | 字符串 | `dns.domain` |
| `GODDI_DNS_ENABLED` | 布尔 | `dns.enabled` |
| `GODDI_DNS_LISTENERS_TCP_ADDR` | 字符串 | `dns.listeners.tcp.address` |
| `GODDI_DNS_LISTENERS_UDP_ADDR` | 字符串 | `dns.listeners.udp.address` |
| `GODDI_DNS_RATE_LIMIT_CLIENT_QPS` | 整数 | `dns.rate_limit.client_qps` |
| `GODDI_DNS_RATE_LIMIT_ENABLED` | 布尔 | `dns.rate_limit.enabled` |
| `GODDI_DNS_RATE_LIMIT_RRL_THRESHOLD` | 整数 | `dns.rate_limit.rrl_threshold` |
| `GODDI_ENV` | 字符串 | `env` |
| `GODDI_LICENSE_CLOCK_TOLERANCE_SECONDS` | 整数 | `license.clock_tolerance_seconds` |
| `GODDI_LICENSE_FILE` | 字符串 | `license.file` |
| `GODDI_LICENSE_PUBLIC_KEY` | 字符串 | `license.public_key` |
| `GODDI_LOG_LEVEL` | 字符串 | `log.level` |
| `GODDI_LOG_QUERY_LOG_ENABLED` | 布尔 | `log.query_log_enabled` |
| `GODDI_LOG_RETENTION_DAYS` | 整数 | `log.retention_days` |
| `GODDI_METRICS_ENABLED` | 布尔 | `metrics.enabled` |
| `GODDI_METRICS_PATH` | 字符串 | `metrics.path` |
| `GODDI_PROXY_ADDRESS` | 字符串 | `proxy.address` |
| `GODDI_PROXY_ENABLED` | 布尔 | `proxy.enabled` |
| `GODDI_PROXY_TYPE` | 字符串 | `proxy.type` |
| `GODDI_SECURITY_ADMIN_ALLOW_CIDRS` | 列表 | `security.admin_allow_cidrs` |
| `GODDI_SECURITY_ENCRYPTION_KEY` | 字符串 | `security.encryption_key` |
| `GODDI_SECURITY_JWT_SECRET` | 字符串 | `security.jwt_secret` |
| `GODDI_SECURITY_LOGIN_RATE_LIMIT` | 整数 | `security.login_rate_limit` |
| `GODDI_SECURITY_REBINDING_PROTECTION` | 布尔 | `security.rebinding_protection` |
| `GODDI_SECURITY_TOTP_ENABLED` | 布尔 | `security.totp_enabled` |
| `GODDI_SECURITY_TRUSTED_PROXY_CIDRS` | 列表 | `security.trusted_proxy_cidrs` |
| `GODDI_SERVER_DARK_MODE` | 布尔 | `server.dark_mode` |
| `GODDI_SERVER_DATA_DIR` | 字符串 | `server.data_dir` |
| `GODDI_SERVER_EDITION` | 字符串 | `server.edition` |
| `GODDI_SERVER_EXPOSE_OPENAPI` | 布尔 | `server.expose_openapi` |
| `GODDI_SERVER_HTTP_ADDR` | 字符串 | `server.http_addr` |
| `GODDI_SERVER_LANGUAGE` | 字符串 | `server.language` |
| `GODDI_SERVER_NAME` | 字符串 | `server.name` |
| `GODDI_SERVER_PUBLIC_URL` | 字符串 | `server.public_url` |
| `GODDI_SERVER_TLS_CERT_FILE` | 字符串 | `server.tls.cert_file` |
| `GODDI_SERVER_TLS_ENABLED` | 布尔 | `server.tls.enabled` |
| `GODDI_SERVER_TLS_KEY_FILE` | 字符串 | `server.tls.key_file` |
| `GODDI_SSO_CLIENT_SECRET` | 字符串 | `sso.client_secret` |

### 密钥类（建议只从环境注入，不写入 YAML）

- `GODDI_SECURITY_JWT_SECRET`、`GODDI_SECURITY_ENCRYPTION_KEY`、`GODDI_DHCP_HA_PEER_TOKEN`、`GODDI_CLUSTER_COORD_PEER_TOKEN`、`GODDI_SSO_CLIENT_SECRET`。
- `production` 环境强制要求独立 `encryption_key`；`jwt_secret` 为默认值时启动会被拒绝（除非显式设置 `GODDI_ALLOW_DEFAULT_SECRET=true` 用于开发）。

### 保留占位相关

- `GODDI_DNS_DNSSEC_ENABLED`：DNSSEC 仍为实验功能，默认关闭，开启后正向/否定应答已签名但**无父区 DS 链式信任**。
- `GODDI_DHCP_HA_*`：内部已有隔离双进程验证；真实跨主机 HA / fencing / 断电仍属 B8.5 外部验收。

> 环境变量不授予角色、epoch、fencing 或受保护写权限；`internal/enterprise` 的 10 个 `ErrNoAuthority` 哨兵恒关闭。


## V2 维护操作的主机服务

默认不启用外部执行。仅在部署方已有独立验证的主机服务时设置环境变量
`GODDI_HOST_CONTROL=enabled`。本仓库不包含该主机服务。由系统管理员独占
`/run/goddi-control` 的写权限，限服务账户连接 `supervisor.sock`。
不得使用回显服务或让 Web 用户指定套接字。没有可信回执时，预检会标记
`blocked`，执行不会报告成功。遇到超时或未确定的提交，先核对主机日志和
`control_operations`，避免换键重复执行。

每个 Unix 流连接传输一条换行结尾的 JSON 请求，含随机 nonce、subject
（用户与会话摘要）、operation（去掉 /api/v2/ 的路径）、phase、key 和 parameters。
服务必须校验调用进程，按主体、操作和幂等键去重，并在 10 秒内返回含相同
nonce、phase 和 64 位小写十六进制 digest 的 JSON 回执。禁止记录 proof 和确认文本。

- prepared 要把挑战、主体、到期时间、操作对象、哈希与权威状态绑定，保存至执行时。
  挑战有效期两分钟。除配对使用 proof 外，confirmation 填预检返回的摘要。
- fence-verified 仅在独立确认隔离、证据归属、目标节点及 epoch 后返回证据哈希。
  客户端提交和数据库 pending 记录均不能证明隔离。
- committed 必须先重新核实挑战、配对证明或双流诊断、启动身份、仲裁、围栏与 epoch CAS。
  升级必须校验发行签名与回滚能力，恢复只允许在隔离且已围栏的环境校验并执行。
  完成后返回原预检摘要。不能在时限内确认结果的服务不得提前报告成功。
- delivered 按 routeId 和 revision 查询启用的路由，核准目的地并验证实际投递后返回回执摘要。
