# GoDDI Enterprise V3.8-READY｜唯一实施规范
2026-12-07 · V3.7-DDI 再评估与实施收敛。文档不是已运行产品。下述“必须/禁止”是实施约束，“候选”只能经指定 ADR/实验定稿；本地验收阈值不是生产 SLA。

## 0. 使用规则与完成定义（RULE-00）
- 入口仅 `README.md`、`AGENTS.md`、本规范。规则索引 `contracts/authority-index.json` 确定每类规则的唯一所有者；`archive/V3.7-DDI.zip` 是完整只读历史证据，不是当前指令。禁止将旧 README、G 阶段说明或 NATIVE_ONLY 分支与当前规范并行执行。不得在仓库中展开归档并让 AI 自动加载历史 AGENTS。
- 优先级：用户已确认 DEC（§1） > 本规范强制语义及对应机器合同 > 参考模型/候选 schema。机读合同与本规范不一致，不能自行择一；记录冲突、修正两者并跑反例后再实施。参考 SQL/codec 不可直接充当生产迁移或 wire 实现。`contracts/features.csv` 定义范围，`pages.csv` 定义页面，`openapi.yaml` 定义目标接口形状；实际已部署功能和接口不因目标清单未列而删除。
- 唯一开发环境：当前一台 macOS + 本机 OrbStack（MAC_LAB），不允许远程 Docker/CI、额外 Linux 主机或物理设备，也不允许退回纯 macOS 来豁免 Linux 测试。生产目标仍 Linux。S1、H2、R3 已列功能全部本地实现验证；生产发布按特性放行。
- 本地 M0–M9 与生产 G0–G9 两轨：`qa/mac-gates.json` 唯一调度本地任务；`qa/gate-contract.json` 仅生产认证。功能表内 G 编号是追踪标签，映射到 M 同编号；不是本地先做硬件的前置条件。LOCAL_COMPLETE 必须全部本地适用子项及历史回归真实通过、同候选构件、M 门禁、独立原始证据复核；真实硬件/现场/法务单列 DEFERRED_EXTERNAL，不得阻塞不依赖的本地工作，也不得冒充已验证。只有独立生产审批才 GA。
- 状态：NOT_RUN（未执行）、RUNNING（执行中）、PASS_LOCAL（实际本地通过）、FAIL（执行失败）、BLOCKED_LOCAL（本地条件或规范未闭合）；DESIGN_PASS 仅参考/静态检查。生产 DEFERRED_EXTERNAL 不是本地 PASS。任务阻塞时记录原因、证据、恢复命令，继续无依赖任务。禁止未经批准发布、推送、破坏用户数据或重置工作树。

## 1. 不可变更决策与范围（RULE-01）
- DEC-001：商业新增自有代码闭源，旧 MIT 权利保留；必须法务/SBOM 审计。禁止复制 Technitium GPL 源码、翻译 GPL 源码后闭源分发。独立协议实现、公开资料与功能参考允许；第三方进程边界由法务确认。
- DEC-002：禁止自动接管，最多两台，无强制仲裁/第三节点。心跳、超时、VIP 漂移、租约时间均不授权升主。
- DEC-003/004：Professional S1 单机；Enterprise H2 两台上限；永久或年度订阅、30 日宽限；到期不停止既有 DNS/DHCP、续租、复制、恢复与必要管理；具体订阅新增特性限制不得造成数据面停服。
- DEC-006：合法 owner 镜像失联时只要本地权威存储及身份健康，继续提交并 ACK；持久保留未复制事件。断链期间不保证零 RPO。
- DEC-007：重连仅在同身份/epoch、完整链、Lease/Facts 双水位、投影一致时自动恢复；异常人工隔离。
- DEC-008：接管/危险恢复单名授权管理员、近期 MFA、实际 fencing、风险校验、原因、完整审计；不以第二人审批作为强制条件。
- DEC-009~019：全管理员 MFA，默认认证，安全管理员协助、恢复码、物理控制台离线应急、认证 BMC/KVM；值守告警、限速封禁、可信撤销缓存固定上限 24 小时；受控自动更新。具体旧决策语义以 V2.1 合同为准，M0 查全编号映射，不自行改变。
- DB-001：SQLite 独立 WAL+FULL、应用层复制为目标，先完成 MySQL 真实能力审计和 POC；失败重新 ADR，禁止直接 GA 或暗自改数据库。
- DNS-001：双节点 DNS 独立应答，签名配置版本及 LKG，独立缓存。
- LIFECYCLE-001：不重写，expand/migrate/contract。

产品路线：Technitium 的易用性、Infoblox 的企业 DDI 功能、Go 轻量部署、安全双机。独立实现，不复制 GPL 源码或专利实现。Go/chi、现有 miekg/dns、insomniacslk/dhcp、modernc SQLite、Goose、gRPC、Vue3/TypeScript/TDesign，依赖以真实仓库锁文件为准。生产单文件、内嵌 UI、systemd；无需 Redis/Kafka/K8s/外置数据库。递归引擎替换或分进程需 ADR；不得因文档升级重复迁移前端。单管理域、站点/VRF 与资源级 ACL；不做全球 Grid、多节点共识、通用插件市场、默认 AI 自动修复。默认简体中文，英文完整，默认 Asia/Shanghai，可设置 IANA 时区；语义见 §6.2。复用暗/亮主题。

|交付档|内容|生产放行条件|
|---|---|---|
|R1/S1 Professional|单机权威/递归/转发、DHCPv4、IPAM、DDNS、导入导出、告警、审计、TLS/MFA、备份、许可|G0–G3、G6–G9 对 S1 适用项通过；清楚标出未放行的协议|
|R2/H2 Enterprise|R1 + 双 DNS 独立服务、配置双节点发布、DHCP 单 owner、失联持续、复制追平、人工接管、灾难恢复|G0–G9 全部实测通过；不存在自动接管路径|
|R3 增强|完整 DNSSEC 签名链、DHCPv6 IA_NA/IA_PD 及 HA、DoQ 等独立互操作、OIDC/LDAP、网络发现增强、GSLB 健康策略|每项独立 gate，通过一项只开放一项，不整体宣称已实现|



1. 安装引导：选 S1/H2，管理 IP/HTTPS 证书、管理员 MFA、网卡、网络检测、许可、备份路径。先仅管理面启动，预览监听冲突；明确确认后才启 DNS/DHCP，H2 先建 owner 后启业务。
2. IPAM 建站点/VRF/网络空间/网段，校验重叠/网关/排除；从网段生成 scope、池、DNS 区域/反向区域草案。审批授权人发布，系统展示预期影响及节点生效。
3. DNS 建 zone、编辑记录、查询模拟；批量操作预检、版本差异、发布、回滚为新 revision。DHCP 建池、保留、option、relay 条件、客户端测试，禁止修改覆盖活跃 lease 的范围。
4. 日常排障：通过 IP/MAC/ClientID/DUID/FQDN/租约定位对象及来源；交叉链接 DNS 记录、scope、最近事件、探测结果。可导出带时区的证据；敏感数据按 RBAC 脱敏。
5. 双机运行：展示 owner、role、epoch、两方向水位（lease/facts）、未复制承诺、配置 applied revision 与 LKG，故障逐层诊断。备机页面无隐式接管；显式危险操作走 fencing、MFA、审计。
6. 运维：定期备份、恢复验证、证书/许可证提醒、安全更新预检、维护窗口、分批升级及回滚；服务继续运行或明确故障边界。

功能 ID、优先级、发布档、可测试合同见 `contracts/features.csv`；已实现/已验证状态只能由实际仓库证据更新。支持场景：单站点或多站点集中 relay；重叠 VRF 仅在 DNS view、relay 与地址域能明确识别时放行；不允许推断客户端来源归属。

### M0 代码观察基线（非本轮源码审计）
上一轮已观察 `19a4c15ff67dfb926fbc0cea905ed3b21475fee1`（2026-12-06，v0.25.1）。本轮未重新拉取全仓。观察到已有 TDesign/i18n、DNSSEC 部分实现、加密监听、SQLite policy；SSO/通用集群/App runtime 存在 501；管理 TLS 默认关闭；HA StatePaused 旧断链策略与 DEC-006 冲突；普通配置备份未覆盖所有 DR 密钥/IAM/审计。M0 必须重新审计当前 HEAD，逐项验证而不是把观察当现状结论。旧 V2.1.9-R1 146 用例与仓库真实回归纳入历史 union；若原件不可取得标缺口，独立开发继续，完整 LOCAL_COMPLETE 暂不放行。现仓路径、行号、测试、迁移、已有用户修改及版本差异为实际证据。

## 2. 架构、权威数据及配置发布（RULE-02）
```mermaid
flowchart TB
  UI[TDesign Web / CLI / API] --> AUTH[HTTPS chi + Auth/RBAC/MFA]
  AUTH --> CTRL[配置事务/发布/审计/IPAM]
  CTRL --> C[(control SQLite)]
  CTRL --> B[签名版本 / LKG]
  B --> DNS[权威引擎 / 递归 / 策略]
  B --> DHCP[DHCP owner gate / 租约引擎]
  DHCP --> L[(lease SQLite / 事务事件与 facts outbox)]
  L --> PROJ[幂等投影消费]
  PROJ --> CTRL
  L --> MIRROR[mTLS 双水位复制]
  DNS --> LOG[有界异步日志与指标]
  DHCP --> LOG
  MIRROR --> PEER[对端被动租约副本 / 独立 DNS]
```

逻辑模块：authdns/resolver/policy、dhcp/protocol/lease/ha、ipam、configpublish、identity、audit、backup、license、observability。先映射现有 internal；handler 不直接写库或设 owner。服务层 ACL/版本/业务不变量；仓储控制事务。DNS 热路径使用不可变内存视图，无 DB 查询；资源池、日志、存储分离。单体进程崩溃可同时中断本机服务，goroutine 不是独立故障域；管理 handler 局部 recover，若资源/故障测试证明不足，评审同一二进制不同 systemd unit，非默认微服务。

租约权威存储唯一决定 binding、hold、quarantine、配置激活约束、epoch、promise、事件、facts 与接管事实；控制库负责草案/规划、IAM、非动态 DNS、投影；日志仅诊断。H2 全组单 owner 同时为配置 writer，保留现有 scope group 但禁止跨节点分组双活。IPAM/DDNS 投影不得反向分配；跨库无全局原子。控制库故障时只要 lease 权威、配置 LKG 和本地安全条件健康即可继续；数据面不依赖报表/外部日志。普通查询日志异步有界丢弃计数；权威事件及强制审计不可静默丢弃。

`activeRevision` 是已提交的集群配置单调序号；`draftId` 是 UUID；`draftVersion` 为从 1 开始的草案内容版本；`validationId` 是验证记录 UUID。均不互换。创建草案绑定当前 activeRevision（空库为 0）；允许保存过时草案，但不允许直接发布过时基线。所有 JSON int64 用规范十进制字符串，Go 解析前检查上界；初始 0 仅用于尚无配置/水位，非普通 epoch/revision。

1. `POST /config/drafts` 创建草案，返回 Draft 与 `X-Draft-ETag`；`GET /config/drafts` 与 `GET /config/drafts/{id}` 可恢复编辑。草案为逻辑不可变 base + changeset；不要求物理复制整个 DB。草案作用域访问检查包含 base、引用资源和所有受影响对象。普通配置 GET 不带 `X-Draft-Id` 只读 active；带 ID 只读该授权草案。用户 UI 进入编辑前显式选择/创建草案，不在后台自动发布。
2. DNS zone/record/view/forwarder/policy/resolver、DHCP scope/pool/reservation/option/class、IPAM site/space/VLAN/subnet/address 的目标写接口必须带 `X-Draft-Id` 和 `X-Draft-If-Match: "d:<draft UUID>:<draftVersion>"`。这是草案聚合 CAS，不是假借 HTTP If-Match 校验另一资源。成功 mutation 同 control transaction 增加版本（+1）、更新内容摘要、清空 validation；响应 `X-Draft-ETag` 是新版本。不携带草案 ID → 400 DRAFT_REQUIRED；不存在/无权 → 404/403；缺 CAS→428；过期→412。任何失败不改 active、不半修改草案。普通非草案资源的 If-Match 采用实际资源强 ETag（`"r:<version>"`），不能使用 `*`/弱 ETag/多值绕过 CAS；GET 详情或写响应返回 ETag。IPAM asset 观测不属于分配授权；任何可分配地址变化必须经上述草案路径。
3. 导入预检必须绑定草案、版本、内容摘要、actor、artifact digest、解析版本及有效期；预检不改变草案版本。应用导入必须同一草案 CAS，重新验证权限与引用；原子写入 changeset，不得部分写 active。大文件通过 artifactId，不允许客户端路径或远程 URL 作为导入来源。`GET /config/drafts/{id}/impact` 是当前草案影响分析；历史 `/config/revisions/{id}/impact` 只读历史事实，不可用作新草案授权。
4. `POST /config/validate` 输入 draftId/draftVersion/contentHash；输出 Validation（有效性、错误、baseRevision、expiresAt）。验证操作不增加内容版本；对同一 cut 做静态/业务预检，任何编辑使旧验证失效。验证不保证发布成功：live lease 和权限会变化。验证有效期默认隔离 POC 15min，生产配置与威胁评审确定。`POST /config/publish` 绑定 draftId/version/validationId/contentHash/expectedRevision，重验 draft、base、actor、当前资源 ACL、时钟、live lease、状态和 H2 peer。校验成功持久接受 command 后返回 202 Location job；禁止解释为已生效。相同草案 cut 只能存在一个有效 publish command。出现两用户同时发布以单配置 writer CAS 决胜；另一方 409/412 并提示 rebase 新草案。禁止静默自动 merge。
5. active 生效精确定义：对同时影响 DHCP/DNS 的 bundle，先 stage 完整不可变内容（带签名/哈希/版本/父版本）在节点磁盘；H2 健康时两端 durable stage receipt 必须存在；随后 lease authority 单一 writer 暂停相关分配 permit/写入，验证当前约束、live promises、隔离范围；一次事务提交 activation record + 生效 allocation revision + 完整可重放 bundle bytes/引用（引用必须在事务前 durable、可验证且不可删除）+ 两流事件 manifest + command result。DNS-only 变更也走同一配置 writer，避免不同版本语义分叉，S1 不要求 peer；不依赖两 SQLite ATTACH 全局原子。权威 activation commit 是逻辑不可逆的生效边界；control DB 中 published 状态是派生记录，恢复须 reconcile authority 决议。事务前失败不生效；事务后崩溃不再执行同一命令，不回退旧配置，先重建本机 active view 再开放相关 DHCP permit。节点加载失败只允许已知安全的 DNS LKG，不可让 DHCP 继续用旧约束分配；UI 区分 authority committed、DNS applied、DHCP ready、peer unknown。H2 副本仍不发 DHCP；对端 DNS 加载独立，应用不完整 = partial，冻结后续普通发布直至对账。不得把两个独立节点当一个全局原子事务。
6. publish 与已提交待发送 ACK 并发：先封闭受影响范围旧版本新 permit，已发出的承诺仍保留；未发送的旧 attempt 在旧版本不再 active 时取消；若在途 permit，drain/确认上界之后才切换并保留这些已 durable promise。不通过缩池、删除地址、rollback 解除承诺。旧版 ACK 发送不应超出原持久安全期限。
7. `POST /config/rollback` **只**创建从历史内容派生的新草案（201），需人工 validate/publish 后产生新 revision，绝不直接激活；相同内容 hash 合法但 revision 必须不同。`DELETE /config/drafts/{id}` 只丢弃未提交草案，若发布在途或已生效拒绝；不能取消已提交的权威操作。

发布补充：stage receipt 后、authority commit 前若发现 peer 断链，普通发布拒绝；commit 已发生则对账，不回退。对 peer 健康检查不能许诺与远端状态全局原子，权威事务内记录最近已验证 cut/receipt 和本地连通证据；提交后失联标 partial/degraded。发布临界区先封闭旧发送 permit 并 drain，禁止只在 HTTP 层加锁。未知地址或承诺的配置变更拒绝；控制库派生结果不得撤销 authority。

## 3. DNS、DHCP、IPAM 协议（RULE-03）
### 3.1 DNS
**请求决策**
解析请求、校验 header/opcode/QNAME/QCLASS/EDNS、包长，限制 UDP/TCP 资源；识别监听器/view（显式来源 ACL，冲突拒绝发布），命中权威 zone 优先；权威结果不被递归缓存/过滤意外覆盖。没有权威时检查递归 ACL、策略（allow 优先级明确、block/refuse/NXDOMAIN 等动作显式）、条件 forward/stub 或迭代根解析。RD=0 不启动上游递归或转发；允许本地权威/允许读取的已有缓存或 referral，未命中时按策略返回 REFUSED，不伪造 NXDOMAIN；区分 NXDOMAIN 与 NODATA；拒绝开放递归；正确设置 AA/RA/AD/TC/Rcode。DNS64、DoQ、GSLB 等独立 gate。DoH GET/POST 符合 RFC 8484，TLS 证书链、内容类型、消息尺寸及超时有界；DoT TCP framing。

权威：primary/secondary/forward/stub 的类型区分；正向/反向 IPv4/IPv6；SOA、NS、A/AAAA、CNAME、MX、TXT、SRV、CAA、PTR、DS 等强类型字段校验；规范化 IDNA/末尾点/大小写，DNS 长度限制，禁止 CNAME 与普通记录共存，zone apex CNAME 禁止；wildcard/delegation/glue 按 RFC 处理。记录操作为 changeset 原子校验并推进 SOA serial（RFC1982 回绕比较）。XFR TCP + TSIG RFC8945 + ACL；NOTIFY 触发 secondary；IXFR journal 完整时增量，否则 AXFR 回退并明确告警；导入 BIND zone 先解析预览、验证、回滚，拒绝任意文件读取与路径穿越。

递归：目前实现先审计是否真的支持全迭代及 DNSSEC 验证，转发不等于递归。采用缓存 TTL、负缓存 RFC2308、EDNS、随机 source port/ID、bailiwick、CNAME 跳数限制、上游超时/退避、重复查询合并；DNSSEC 验证与 DNSSEC 签名分开验收，bogus 不当 secure；缓存键含 view、策略、验证上下文；缓存预取/serve-stale RFC8767 需显式开关及 TTL 规则，不对 bogus 伪装成功，不泄漏其他 view。可选 ECS 默认关，限制隐私泄露。QNAME minimisation 需要真正递归才启用。默认缓存目标 100k 条/内存上限可调，按实际测试校准。

DNSSEC：已有源码能力保留；R3 放行要求签名、KSK/ZSK、rollover、DS 上游父区验证、过期签名/时钟漂移、否定证明、secondary、备份私钥、错误 DS 回滚；算法遵循当前标准和实测，默认策略由安全评审。不开启未通过链路验证的签名。

安全：私有上游允许须显式批准（内网正常用途），限制管理 API 的任意网络访问，防 SSRF；DNS 反射/放大、RRL、TCP 并发、递归请求总预算；诊断工具使用受限目标、超时、审计。测试用隔离 DNS，不向公网发送压力。

附加判定：FORMERR/NOTIMP/REFUSED 分别用于格式错误/未实现 opcode/未授权；RA 反映客户端递归权限；AD 仅按 RFC4035/6840 设置；CD=0 的 bogus 返回 SERVFAIL，CD=1 按验证策略允许返回未验证数据但不得将 bogus 标为 secure；缓存不得使 CD=0 复用未经验证的 CD=1 结果。DO 控制 DNSSEC RR 返回，不等同于 CD 或验证成功。缓存键含 qname/qtype/qclass/view/policy revision/验证上下文，不存客户端 ID；NXDOMAIN 与 NODATA 分别按 name、name/type 缓存，受 SOA 限制。最长 zone 匹配、empty non-terminal、closest encloser、referral/glue/CNAME 链独立测试。条件转发失败默认不向公网泄漏内部域名；显式例外需授权审计。加密上游校验 hostname/CA；filter priority 小值优先，冲突拒绝发布；未知 view 无隐式 fallback。RFC9520 失败缓存与 RFC2308 否定缓存分离，限制重试风暴；serve-stale 遵循 RFC8767，过期签名不置 AD。secondary 遵守 refresh/retry/expire，过期不权威应答。TSIG RFC8945。DNSSEC 验证、签名及 DoH/DoT/DoQ 分别本地互操作、分别生产放行；不以监听器存在冒充握手通过。

**记录、区域和解析合同（R1，DNS15 等 R3 能力除外）：**
- RRset 唯一键=(viewId,zoneId,规范 owner,type code,class IN)，同 RRset TTL 一致；草案允许分步调整整组 TTL，validate/publish 必须拒绝仍不一致的 RRset；在线整组修改随发布原子生效，规范化二进制 RDATA 去重。权威只管理 IN；同一 view 禁止重复同名 zone；SOA 唯一、apex 必有 NS；配置默认 TTL 不覆盖显式 TTL。RDATA 按 RFC wire 解析再序列化，展示保留转义；不以普通字符串分割 TXT 等。支持 A/AAAA/PTR/SOA/NS/CNAME/MX/TXT/SRV/CAA/DS/DNSKEY、DNAME/NAPTR/TLSA/SSHFP/SVCB/HTTPS/URI；SPF 仅兼容导入与应答，推荐 TXT；未知真实 RR 用 OTHER+rrtypeCode+RFC3597 格式，拒绝 OPT/ANY/AXFR/IXFR/TSIG 等元类型、重复命名 type code。签名区 RRSIG/NSEC/NSEC3/NSEC3PARAM/DNSKEY 等引擎拥有记录只读；签名密钥走独立 R3 门禁，不以可编辑 RDATA 代替签名。
- primary 不允许配置 primaries/forwarderId；secondary 必填 primaries（地址/FQDN、端口、可选 TSIG 引用），不允许手工编辑其 RR；NOTIFY 只触发授权刷新。forward/stub 必填同 view forwarderId，不能创建权威 RR 或标 AA；stub 指定可信初始权威服务器，后续 referral 按迭代处理，forward 只交指定递归上游。transferAcl 与 TSIG 引用按来源/权限校验，默认拒绝区域传输；notifyTargets 仅 primary/secondary 合法配置。密钥不在普通 zone GET 返回。
- 反向区：IPv4 八位、IPv6 nibble 边界可自动生成 in-addr.arpa/ip6.arpa；非边界自动生成拒绝并提示手工规划（IPv4 可用 RFC2317 委派），不得生成错误覆盖区；PTR 不强制全局唯一，DDNS 所有权仍独立。

### 3.2 DHCP 与 DDNS
R1 DHCPv4（RFC2131/2132）：DISCOVER、OFFER、REQUEST、ACK/NAK、INIT-REBOOT、RENEW/REBIND、INFORM、RELEASE、DECLINE；明确区分 no response 与 NAK，只有 authoritative scope 对非法请求按规范 NAK。根据本地接口、giaddr、受信 relay、option82、显式网络空间选择 scope；不能信任客户端自行附加的 relay 信息。多 VRF 识别失败拒绝分配。

Option 优先级：reservation > client class（显式 priority，不允许同级冲突） > scope > global，必需 option 由服务器验证；地址/时长/路由 option 类型编码与长度检查，vendor/custom option 类型受控；保留 server identifier 与 message type 不可随意覆盖。支持 1/3/6/15/42/51/54/58/59/66/67/82/121 等按 RFC 逐项测试。新动态承诺默认 lease=3600s、T1=1800s、T2=3150s；未显式配置时 T1=floor(lease/2)、T2=floor(lease*7/8)，必须 0<T1<T2<lease；DDNS option81 见本节规则。

DHCPv6 R3：RFC9915，DUID/IAID、IA_NA、IA_PD（prefix 长度冲突检查）、stateless 信息请求、relay、租约 preferred/valid lifetime、Reconfigure 安全、IPv6-only 和真实客户端互操作；v6 HA 独立验收，不声称 RFC8156 wire 兼容，除非实现并验证。RA/SLAAC 与 DHCPv6 明确不同，不承诺路由器功能。生产环境不可未经授权发 DHCP/RA。

地址分配：scope/pool/exclude/reservation/client class 与真实接口/giaddr/可信 relay/option82 一起决定 network space；校验范围、网络/广播、网关、静态资产。身份优先 client-id，无则 chaddr+scope；不可全局 MAC 唯一；DHCPv4 client-id/MAC 可伪造，不能当人类认证。OFFER 也占用短期独立 hold；OFFER hold 60s；新动态租期范围300–86400s（产品策略，改变范围需 ADR），历史更长承诺不得截短。冲突探测辅助，不以 ARP/ICMP 无应答证明可分配。网络空间无法判定即拒分配。

RFC2131 是互操作基线，不能把产品更严格的安全拒绝写成 RFC 原文。只在显式启用的可信接口/relay 接收 DHCP；监听权限、网段、owner 权限独立验证；解析错误静默并计数，避免向伪造源反射。REQUEST 分类先验证 `ciaddr/option50/server-id` 与报文状态：SELECTING 有 server-id+requested IP，ciaddr=0；INIT-REBOOT 无 server-id、有 requested IP、ciaddr=0；RENEW/REBIND 无 server-id、ciaddr 非零、不接受矛盾 option50。无法分类拒绝或静默，不分配。SELECTING 指向其他 server-id：静默；只允许释放与当前 xid、身份、scope 匹配且确认从未升级为承诺的本次 OFFER hold，不得释放历史 binding 或其他 xid 的 hold。INIT-REBOOT 只有确知错误且对网段具权威时 NAK；未知时静默。RENEW/REBIND 验证原 binding 与可达网络；已过期重新走安全分配，不凭 ciaddr 夺地址。INFORM 仅配置信息，不建立承诺、不返回租期/T1/T2；INFORM ACK 走普通发送许可，不强制生成租约 ack_attempt（分配/续租 ACK 才要求 promise/attempt）。DHCPv6 Information-request 的 Reply 同理；承诺 IA 的 Reply/Rapid Commit 必须逐 IA 原子持久化承诺后发送。所有输出（OFFER/ACK/NAK/INFORM ACK）走统一 owner listener gate；mirror/fenced/recovery-unproven 不发送任何 DHCP 包。

承诺模型：旧 `promise_record(lease_id,lease_version)` 保留以追踪每个版本的保守最长期限，新增 `ack_attempt` 对每次可能延长网络承诺的发送记录单独 attemptId；同一 leaseVersion 可重传，但不得使原期限延长。若重传时原记录允许的剩余时长不足，必须先 durable 提交新 attempt/必要的新 lease version；否则静默。使用整数 UTC 毫秒计算 `safeReuseAt = latestSendAt + leaseDuration*1000 + networkClockMarginMs`，同时保存 bootId 和进程单调 send deadline；运算检查溢出、时间不可信或历史无限租期→无限期禁止复用，而不是 max-int 加法。RFC 允许无限租期；新 H2 动态承诺默认不提供 0xffffffff，导入历史无限租约不可截短或自动回收。旧租期从长改短不改变已承诺安全期限；历史 scope 读接口可呈现 uint32 期限（含 0xffffffff），新建/变更租期仍按本节范围；不得把未知期限当作 0。

伪代码（逻辑合同，实际 Go 路径由 M0 映射）：
```
parse_and_classify(packet); check_trusted_ingress()
owner_precheck(); acquire_authority_writer()
check_current_epoch_config_constraints_and_binding()
write_binding_and_promise_attempt_and_lease_facts_manifest()
commit_full_or_no_ack(); release_authority_writer()
await_matching_peer_durable_receipt_with_bounded_budget_if_healthy()
permit = acquire_send_permit(epoch, boot_id, config_revision, attempt_id)
if permit.invalid_or_expired or time_uncertain: do_not_send()
else send_with_bounded_socket_deadline(lease_duration_within_record)
release_permit(); record_observed_send_result_best_effort()
```

任何 durable 成功但发送结果未知都按可能发送；UDP success 不是客户端接受。收到 RELEASE/DECLINE 或看不到 ARP/ICMP，不是强认证的“旧端点已停止使用”；默认标记 release-pending/quarantine，仍保留原承诺到可证实安全期限；只有经独立受信证据（明确地址撤销、隔离、客户网络强认证策略并已验证）才可提前解除。此为安全优先产品策略，可能牺牲池利用率，UI 显示 hold 原因。任何逻辑释放必须同步检查新 owner/版本，旧事件不得释放新绑定。地址占用与回收遵守下段 hold 规则。

DDNS 权威投影：事件按 scope/space/lease ownership，比较 (epoch, seq, leaseVersion)；同一事务保存 applied cursor+对应 DNS 修改。外部 DDNS 的 A/PTR/DHCID 各自幂等，部分成功不可回退已合法的新记录；旧 epoch delete 仅匹配确切旧 owner，不能删除新/手工记录。后台投影故障不回写租约权威。

地址承诺必须有独立区间 hold，不随 lease 状态释放。实现合同见 `contracts/hold-reference.sql`（空库参考）。IPv4 用 4-byte、IPv6 16-byte big-endian，区间端点包含、同 space/family 任意重叠拒绝，跨 VRF 可重叠；续期只延长同一 hold。NULL 代表未知/无限期，不能用溢出整数。释放操作是一次 authority CAS：验证可信时间或独立证据，写不可改审计并原子解除 hold；生产不得开放任意 SQL 或 OR REPLACE。ACK attempt 与 hold 同事务持久化，发送上界既用 wall clock 保守值又用本次 boot 的 monotonic deadline，过期不发；重发延长承诺先新事务。进程重启、时钟跳变、未知发包结果不得缩短期限。旧 promise/attempt 导入严格解析时间，无法确认即 NULL。对 DHCPv6 IA_PD 任意相交均阻止，RA/SLAAC 独立，DHCPv6 不配置默认网关。

**作用域、地址池及双栈配置合同：**
- `subnetId` 唯一决定 family 与 network_space；每个叶子子网每 family 至多一个活动 scope（多个 pool），禁止在 container 子网分配。directInterfaces 是本节点明确授权接口；relayRules 以受信 sourceCidr + linkAddress（v4 giaddr / v6 link-address）和可选 option82 circuit/remote 原始字节精确匹配；必须唯一匹配 scope，不能按列表顺序猜测。v6 接口 ID 等 relay 细节在 R3 wire ADR 定稿。旧 relayCidrs 仅兼容迁移输入，不能单独授权分配；启用前转换并验证，歧义拒绝。H2 映射两个节点接口身份，不要求接口名相同。
- IPv4 动态池 start/end 为同叶子子网内包含式地址区间，排除网段/广播/网关、静态、保留、exclusions、有效 hold；池互不重叠，即使禁用亦先预检；/31 /32 只支持规划，不创建动态池。IPv6 kind=address 为 IA_NA，kind=prefix_delegation 为 IA_PD；IA_PD start/end 为同一父前缀内已对齐的首末可委派前缀基址，delegatedPrefixLength 必填且大于父长度、≤128；区间覆盖至末前缀尾，排除段同样按委派单元校验；禁止与任何独占地址/前缀占用重叠。地址池不得填 delegatedPrefixLength。未提供 kind 默认 address；生产 R3 未放行前禁止启用 v6 pool；隔离实验允许实际启用并测试。R3 可在独立地址空间建专用 PD 父前缀，不能把容器池当作普通主机地址。新 v6 valid=leaseSeconds；preferred 默认 floor(valid*0.8)，0≤preferred≤valid；v4 禁止 preferred。
- 保留 identityType 明确 client_id/mac/duid_iaid_na/duid_iaid_pd，clientKey 使用规范十六进制字节（MAC 固定6字节、v6 DUID+4字节 IAID，编码在 M2 wire fixture 确认）；缺类型的旧数据迁移审计，不能猜测。保留必须在本 scope 地址/PD 资源内、排除普通动态候选；不与其他身份、静态或有效 hold 冲突。管理员修改保留不自动夺址。
- Option family 缺失仅旧 v4 兼容，v4 code 1–254，v6 1–65535，具体协议保留码及必需字段禁止普通配置覆盖；level=global 无 targetId，其余必须指向同 family 的正确对象；同 family/level/target/code 唯一。class 匹配使用有界声明式表达式，禁止执行代码；优先级小值优先，同级冲突拒绝。IPv4/IPv6 地址列表、整数、路由、域名和 hex 都按 option 类型校验长度/编码。
- DDNS `ddnsMode` 默认 disabled；server 模式服务器承担 A/AAAA/PTR，negotiated 模式依据客户端 FQDN option81（v6 option39）及本地批准策略确定责任；实际 flags 与响应匹配。启用需明确授权正向/反向 zone ID、同 space/view、合法后缀，禁止越区或覆盖手工记录；由 authority outbox 触发，不同步阻塞 ACK。无 DNS zone 或投影故障时告警、可重试，不伪造更新成功。
- `serverIdentifier` v4 必须是该节点在客户端/relay 可达的合法地址；缺省按可信 ingress 选取，禁止假冒对端。H2 人工接管后旧客户端 T1 单播可能失败，T2 广播/relay REBIND 才可恢复；不得声称无缝 DHCP 接管。若将来引入 VIP/server-id override 必须单独 ADR 和实际网络测试，不属于默认实现。

### 3.3 IPAM 与发现
数据模型：组织（单管理域）→network_space（稳定 UUID，路由/分配域）→子网→地址；站点是位置归属，不是地址唯一性边界，network_space 可覆盖多个站点；VLAN 唯一性限定站点/网络空间；同 space 不允许同层重叠，容器 supernet 允许严格包含且不直接分配；不同独立 network_space 合法重叠；未能证明对应实际隔离域的重复 CIDR 不准绑定服务。IPv4/IPv6 canonical binary + family，prefix 校验 host bits。地址空间用区间/前缀树而不是枚举 IPv6 /64；分页检索、占用区间统计（IPv6 利用率用受管分配集合或明确分母），避免大整数 JS 精度损失。

状态分两轴：规划（unassigned/reserved/static/pool/excluded）与观察（unknown/active lease/seen/conflict/quarantine/expired），UI 派生状态，不可手工把 active lease 改为 free。Lease 是权威，IPAM 消费事实按 event_id/hash/version 去重；DNS 记录与资产关联使用来源、时间、可信等级。冲突显示不同来源证据，不自动夺址。已使用子网不能直接删除或缩小；预览影响并迁移/等待租约终止，外键 RESTRICT。

发现：R1 CSV 导入、手工资产、租约与 DNS 自动关联；R2 授权网段 ICMP/ARP（本二层）、SNMPv3 只读 ARP/邻居/MAC/FDB/端口，限制并发与速率、时间窗、明确来源；仅探测允许网段，证书/凭据加密；扫描失败不等于空闲。R3 增加云/虚拟化 API connector，默认只读并审计，不自动修改交换机配置。敏感数据可配置保留；导入 CSV 抗公式注入、编码/BOM/大小/行数限制、dry-run、逐行错误下载、原子提交或显式分批；幂等导入 key，导出权限过滤。

IPAM 联动：从 subnet 创建 DHCP pool/DNS 反向区草案；从 DNS 搜索 IP 和主机；从地址查看 lease history、DNS、MAC/端口、最后发现、审计；冲突/池利用率/地址闲置报表按站点/VRF 与时区。API 和 UI 对 VRF 强制显示，禁止全局同 IP 混淆。批量保留/释放高危校验；仅发布后的 scope 可对客户端服务。

静态/排除/保留进入权威配置发布与 hold 校验；发现观测不授权分配。MAC 随机化、FDB 时效、来源/置信度需呈现；只在授权实验网络探测。

**IPAM 业务闭环：** network_space UUID 是唯一占用域，同一路由域跨站点复用该 ID；站点改名/迁移不得改变地址域，已有活跃承诺不允许直接跨域迁移。站点字段为归属/展示（旧 siteId 作为主归属，siteIds 为含主归属的显式站点集合，迁移由 M2 ADR 确认），不可用站点名/VRF 显示名拼接生成新占用域。容器可严格嵌套，叶子不能包含/相交另一叶子，父节点不允许环；IPv4/IPv6 使用规范 CIDR，拒绝 host bits 非零；VLAN 1–4094，0/4095 不作业务 VLAN。统计分别给出池总区间、排除、静态、保留、有效租约/hold、隔离、未分配可候选；区间并集去重，候选=池减所有不可用区间（未知占用不得视为空闲）。规划利用率与实际观测率分开展示；无观测不意味着实际可用，IPv6 数量用任意精度十进制字符串。父容器删除或迁移必须检查全部后代及现有 scope/hold，禁止级联删除权威承诺。子网→草案→发布→客户端真实取址→DNS 查询→IPAM 投影→审计，是 M2/M3/M6 联合验收链，不以单独 CRUD 通过代替 DDI 业务可用。

## 4. H2 双机、复制与接管（RULE-04）
角色、健康、启动证明、时间、存储、配置、epoch、必要围栏是独立条件。`contracts/state-contract.json` 是统一转换表；S1 仅 solo/disabled；H2 仅 owner/healthy、degraded 或连续运行 owner/recovering 具潜在发送资格。所有 DHCP 输出（含 OFFER/NAK/INFORM）需当前 boot proof、durable storage、trusted time、config ready、epoch matches、required fence valid；全部输出均需有效发送许可与当前 epoch/config/boot 匹配；仅新增或延长承诺的 ACK/Reply 再要求已 durable attempt 与承诺发送 deadline。无承诺信息回复不生成虚假租约。禁止 mirror/fenced/stale/quarantine/write_blocked 发送。DNS 不依赖 DHCP permit。运行 owner 复制链失联时本地 durable 后续服；健康时有界等待对端确认（候选100ms，M5 POC），不占 writer；本地条件失效停止新 permit、排空/关 socket。远端链损坏仅隔离复制且在本地权威仍可独立证明时继续 degraded；若本地权威/身份不可信或疑似双写，则 write_blocked。孤立重启默认 fenced；双方重启必须双向验证真实持久 membership、epoch、磁盘一致性和身份，无法证明均静默。心跳、超时、证书续签、UI、VIP、复制完成均不授予升主。

人工接管：prepare 固定 diagnosisHash、clusterId、目标/旧节点身份与 boot、epoch、双流 cut、配置版本、未知池范围、fence evidence ID、actor/session/MFA/authz revision/有效期；execute 再读取真实证据，禁止客户端传字符串 true 作为 fence。实际持续互斥必须由可信物理隔离/持久 revoke 与受控网络/电源策略保证；仅轮询检测不能保证网络隔离撤销与新主发包之间没有竞态。BMC poweroff 若可自动上电不算持续隔离；认证 BMC 的操作结果也要独立验证业务路径。证据不足不得接管。撤销旧主本地许可→拒新 permit→drain/关闭所有 DHCP socket→持久 fence receipt；外部隔离覆盖 NIC/relay/自动恢复/业务网络/旧版启动。所有旧主恢复都保持围栏直至新 epoch durable、旧权威令牌作废、全量对账且实际发包测试为静默，再人工解除；不可依赖安全前提之外的主动双写试探。

execute 同一 authority 事务 CAS expectedEpoch/membership，写入新 epoch、owner、uncertain ranges、challenge consumption、command result、安全审计事实；commit 成功不自动代表网络服务 ready，重新验证 physical exclusion + boot proof 后开 permit。失败前无 epoch 变化；commit 后响应丢失依 command id/authority fact 对账，job reconciling 或 partial，不重做。原主丢失的未复制承诺范围：如已生效配置缺失，隔离全可能 network space；不能从 mirror 水位判断最后发包。safeReuseAt 依可信 fence 时间、历史最长租期（含无限）、网络在途/时钟误差、安全裕度；未知任一条件即 NULL（无限期），逐地址可信证据才解除。保留已知活跃承诺至上界。

故障切换的 DHCPv4 server-id：客户端 T1 可能向旧地址单播，不能承诺立刻续租。默认两个 DNS 地址下发、DHCP relay 明确配置两节点业务地址（仅合法 owner 回答）；T2 REBIND、relay 转发、server-id、客户端行为分别抓包验收。VIP 非默认依赖；如客户必须单 IP，另 ADR/交换机 ARP/NDP 防脑裂和围栏实测后才放行。DNS LKG 按 §3.1 的 secondary expire 规则。

复制：同 authority txn 的 lease/facts 各至少一条有类型的事件（无业务变化用真实 marker）；事件 ID 全局唯一，重复 txId 只在完全相同 manifest/events 返回原 receipt；跨 txn/eventId/seq fork 拒绝整个事务。预验证所有 payload kind/schema、UUID、十进制 int64 上界、hash、canonical encoding、事务连续范围、epoch/cluster/source 身份、配置版本。参考 codec 的 sample payload 不等于生产 payload schema。对完整事务组 staging 设总字节/事件数限制，默认 POC 每 event ≤1MiB、每 txn ≤8MiB/4096 events、单 frame ≤2MiB（含 framing），批次不能拆开 authority 原子性；超限在源端切分合法业务事务或拒绝，禁止接收端半 apply。目标参数以实际 gRPC framing/网络/内存 ADR 定稿。持久 receipt 必须绑定 receiver/node/epoch/manifest hash/两个 cursor+hash/identity key 并可独立验签；wire major、实际 proto 字段编号、payload catalog、receipt 签名 canonical bytes、rotation、snapshot manifest 全部经 M0 对账、互操作与密码学评审才能定稿；未完成禁止生产 H2，AI 不得自创 wire 或签名格式后宣称兼容。参考事件编码和 schema 仅为新协议 POC；跨版本默认拒绝不兼容写入。

恢复 barrier 固定 cut 及 lease/facts/config/digest 的规范序列，对账时允许后续新写，但仅确认该 cut；追平后在短暂写屏障上再次比较最终目标，确认一致且身份可信才转 healthy；若 fork/gap/身份错误，隔离复制；是否继续本地服务仅按本节首段权威安全条件，不得自动覆盖。snapshot staging 校验完整 manifest、分块 digest/fsync 和 checkpoint 连续性；commit 前不可见；活跃数据集替换须停写/围栏；未知 gap 不跳过。未确认日志不删，安全空间耗尽立即停止新增承诺；应急写也失败则本地禁止发送，外部接管仍需实际 fence。保留日志至双方确认且可验证恢复 cut；不把 control projection cursor 当副本确认。

补充：两流 seq 同 epoch 连续；新 epoch genesis 绑定经签名 takeover manifest、旧链截止与不确定范围。receipt 不以控制面消费 cursor 为镜像确认。校验对端 receipt 不得超前本地或哈希不符；恢复 cut 另包含 effective allocation constraints 与 canonical lease digest。epoch/seq 使用正 signed64 范围，JSON 十进制字符串。所有旧主启动凭据必须持久撤销，恢复到镜像前隔离持续有效。未知 ACK 范围包括可能未复制配置中新增的所有池、保留、续租、隔离资源；缺可信范围扩大至整个可服务 space。若旧主可能再上线或外部隔离可自行撤销，拒接管，不依赖事后轮询。

## 5. 存储、性能、部署和运维（RULE-05）
### 5.1 SQLite 与迁移
目标每节点独立 SQLite WAL，不共享数据库/WAL，不用 rsync 活跃文件。先审计 MySQL/PostgreSQL 分支真实 driver、迁移 SQL 方言、CI 与生产数据；没有测试不要宣称支持。沿用 sqlitepolicy，验证每条 writer connection `journal_mode=WAL`, `synchronous=FULL`, `foreign_keys=ON`, `busy_timeout=5000`（候选），`trusted_schema=OFF`（验证兼容）；实际读取有效值；FULL 依赖底层 fsync 真实性；本地验证进程崩溃，SSD/控制器/真实掉电仅生产轨。不要在 NFS 上使用 WAL。生产只接受通过 POC 的文件系统及磁盘。

建议分 control.db（DNS/IPAM/配置/IAM/审计）、lease.db（绑定、hold、quarantine、权威事件、facts、epoch、游标）、query log（有界独立文件/DB）。现有单 DB 先保持；迁移分库需要 M1 证明事务边界、备份一致性、互操作，不在一个跨库事务假称原子。租约和 outbox 在同一个 lease DB 事务（或者已有权威 WAL 通过审计后唯一采用，禁止双权威）；禁止先改 control 再 ACK。高频查询不进 control writer。优先 read connection 与单 writer，限定 queue/deadline，监测 busy/checkpoint/p99/fsync。预留磁盘容量并提前告警。

模型：network_spaces/subnets/addresses/asset；dns_zones/records/changesets/serials/bundles/receipts/dnssec_keys；scope_groups/scopes/pools/reservations/options/leases/lease_events/facts_outbox/quarantine；cluster_membership/owner_epoch/replication_cursors/fence/approvals/snapshot；users/roles/grants/tokens/mfa/audit/backup/license/jobs。全部 ID 采用 UUID（保留现有 ID 类型，映射迁移）；API 64 位序号用十进制字符串，UTC 时间 RFC3339；IP 用 canonical 地址，数据库 4/16 byte 按 family 约束；事件序号限制 SQLite signed64 范围。`core-ddl.sql` 仅新关键模型的可运行参考，实际表、字段需按 M0 清单核查，不可直接在生产执行。FK RESTRICT、业务 CAS、区间重叠与角色校验由事务层完成。

迁移：预检版本、完整备份+restore 演练，expand 添加兼容字段/表→回填小批次和校验计数、checksum、关联→兼容读写/对账→停旧写者并切换→验证→保留旧数据到窗口结束才 contract；失败恢复旧版本+一致备份或 forward fix，不允许 Down 删除不可恢复租约。版本回滚产生更高 config revision；数据库回滚需确认 schema 兼容，旧二进制不能绕过 epoch。H2 先备后主，旧主未围栏不可改 role；版本不兼容禁止复制并标降级。

备份：配置导出与灾难恢复备份分离；DR 含 DB 一致快照、lease 事件/双水位、配置 bundle/签名、证书、密钥独立加密包、IAM/审计、manifest hashes、软件/schema 版本。通过 SQLite Online Backup API 或已验收停写一致流程；多库以 quiesce/barrier + manifest 一致界限，非原子跨库须可重放对账。远端/离线备份、保留、校验；恢复到隔离环境，H2 默认 fenced，只在重新身份/epoch 校验并人工批准后服务。恢复码/许可证签名私钥不随服务备份明文。严禁复制活动 .db 单文件即认为有效。

每个写连接还必须在事务外设置并反查 recursive_triggers=ON；busy timeout 不等于客户端响应预算。reference hold 只允许明确 INSERT、CAS UPDATE、原子 release 操作；禁止 REPLACE/INSERT OR REPLACE/任意 SQL，错误必须回滚整个 authority txn（ABORT 仅语句）。本地权威变更、双流、权威 command、activation、ACK attempt、围栏与 hold 在各自相关 authority 事务中原子持久；镜像 durable receipt 仅在对端完整事务提交后生成，回执不可能与源端提交跨机原子；对跨库 inbox 更新及消费 cursor 同一事务。同 event id 不同 digest 拒绝；旧库迁移 shadow compare，不做双权威写。旧 schema writer 禁止重新启动。时间列旧 RFC3339 严格解析，新权威 hot path UTC epoch ms；monotonic 不跨 boot 比较。

### 5.2 资源预算与最低本地性能
|指标|基础画像|企业画像（每节点）|通过建议|
|---|---:|---:|---|
|DNS 权威/缓存 UDP|10k QPS|50k QPS|p95≤5ms, p99≤15ms，非预期错误≤0.1%，以同机/同网段分别记录|
|递归冷缓存|500 QPS|2k QPS|报告上游 RTT 与 p95/p99，超时率≤1%（固定测试上游）；不拿缓存 QPS 比较|
|DHCP 存量活跃 lease|10k|100k|0 双分配/0 本地持久已 ACK 丢失|
|DHCP 峰值绑定/续租|50 ACK/s|500 ACK/s|健康/断链各测；p95≤150ms、p99≤500ms；无丢失承诺，候选阈值|
|IPAM 管理对象|100k|1M|分页查询 p95≤300ms，不枚举 IPv6 全段|
|复制|同一负载|断链 1h 后补传|吞吐大于生成速率；目标 30min 追平，完整性一致；实际速率/水位报告|
|持续运行|72h|168h|无不可解释内存增长、无死锁、无丢 ACK、磁盘保留有界|
|掉电|每种目标硬件 ≥100 次|同左|随机在 commit/ACK/receipt/快照点断电，验证已 durable 承诺和投影恢复|

上表为**生产候选测点**（掉电与真实硬件仅 G 轨）。本地强制最低画像及统计定义唯一见 §8；不得把候选 50k/500 当作本机通过前提。分别跑权威/缓存、冷递归、加密、DNSSEC、日志开关、负查询/恶意包、DHCP relay/churn、checkpoint/备份、混合负载、链路故障。记录原始 histogram、CPU/RSS/FD、WAL、queue depth 与 offered/completed。企业节点候选 8c/16GB/256GB，S1 4c/8GB/128GB；按实际配额和客户保留需求定，不是承诺。cache 候选 128–512MiB（按字节限额）；CPU 留25%、磁盘留20%为候选。outbox 预算=ACK_rate×events_per_ACK×encoded_bytes×max_partition_seconds×安全系数（候选2），另加 WAL、索引、快照、备份。500 ACK/s、1KiB/ACK、1h、系数2≈3.6864 GB；30min 追平需总吞吐至少3倍持续生成率。日志量=QPS×采样率×编码字节×留存秒数；50k QPS、200B 全量864GB/日，1% 30日259.2GB，256GB SSD 不保证。普通日志独立预算、满时丢弃计数；权威未确认日志、强制审计不得丢；保留围栏/审计应急空间，硬限停止新承诺。20%/10%告警仅候选，实际以绝对可用字节、未复制增长及应急余量判定。

### 5.3 Linux 安装、监控与维护
S1：Linux amd64，建议候选 4c/8GB/128GB SSD；H2 每节点候选 8c/16GB/256GB 企业 SSD、独立电源、管理/业务/同步网络分离；需实际容量测试。Linux arm64/国产 OS 单独验证。安装包内嵌前端与迁移，签名/sha256/SBOM，离线可安装；沿用现有 binary+systemd，目录 `/etc/goddi` root 配置、`/var/lib/goddi` 状态、`/var/log/goddi` 日志；非 root `CAP_NET_BIND_SERVICE`/`CAP_NET_RAW` 仅必要，systemd sandbox 验证，禁止给 root 全权限。数据目录权限0750，私钥0600或受控组权限。

端口：DNS 53 UDP/TCP，DoT 853 TCP，DoH HTTPS（独立 listener/路由），DoQ 853 UDP 按放行，DHCPv4 UDP67/68、v6 547/546 按阶段；管理沿用6080但 HTTPS，HA mTLS 9443 候选可配置，仅对端 IP；metrics/health 管理网受限，避免公网暴露。真实部署前检查冲突、VLAN/relay、ACL、防火墙、MTU、时间同步、磁盘 fsync。本地禁止 host network，按 §7 在 OrbStack 隔离环境验证实际 DHCP 广播；真实电源故障仅生产轨。

上线步骤：签名校验→创建用户和目录→首次 TLS/MFA/许可→DNS/DHCP 关闭状态校验→创建站点/VRF/池/zone→DNS 测试→授权 DHCP relay/迁移旧 DHCP（先停止旧 owner，避免重复分配）→发布→监控→备份及恢复验证。H2 配对先验证身份、双节点 DNS、全量 mirror、配置 revision；仅 owner 开 DHCP。DNS 客户端下发两个 IP，禁止自动 VIP 漂移用于 DHCP。

可观测：/health 进程存活不等于 readiness；分 dns_ready、dhcp_can_bind、db_durable、ha_role、mirror_lag、config_lag、facts_projection_lag、disk_free、backup_age、certificate_expiry、query_log_drops。指标 label 低基数，不能用 IP/域名/lease_id 作 Prometheus label。P0 告警：owner 写失败、盘满、身份异常、fork、证书失效、未复制水位高、DNS 服务失败；P1：池使用率、延迟、缓存、备份过期。Webhook/Syslog/邮件受控目标，重试/限速/去重、恢复通知和告警投递演练。

维护：备份→检查 schema 兼容→隔离实验验证→备机升级（不启 DHCP）→验证 DNS/复制兼容→主节点维护需明确窗口（DHCP 无自动接管）→升级/恢复→核对 revision/epoch/lease/facts→失败按兼容规则回滚。不可逆迁移须人工确认与离线备份。故障手册按 §4（主盘满、链路断、旧主不可确认、备机盘满、配置签名失败）；导出脱敏诊断包，不泄露私钥和 token。

## 6. API、UI、认证授权与许可（RULE-06）
### 6.1 接口
目标 `openapi.yaml` 为169项候选 /api/v2；M0 将实际 /v1 路由逐项映射 reuse/adapt/new/block，现有未列功能不删；不重复业务逻辑，不允许旧路径绕过新安全要求。M6 用专用 OpenAPI validator 和真实 Go/TS DTO、handler、权限矩阵验证；不是已部署合同。分页默认50、最大200，cursor 绑定 subject/scope/filter/sort/snapshot；稳定 ID tie-break，未知状态 null/unknown，不填0。GET 200、POST 创建201、异步202、PATCH 200、DELETE 204按实际 operation；有引用409；敏感响应 no-store。普通资源强 ETag，草案 CAS 唯一规则 §2。RR-specific rdata/CIDR/option/跨字段约束由服务端强类型验证； PATCH 为顶层字段部分更新（非 JSON Patch）：缺字段保持原值，显式 null 仅允许 OpenAPI Patch schema 明确允许的可选字段，表示移除；数组整体替换（空数组为清空）；必需字段 null、空对象、未知字段拒绝。先在对应 CAS cut 合并，再按完整 Write schema 与引用/协议业务约束校验，全部成功才提交；kind/rrtype 转换需同一请求清除不适用字段，不隐式遗留或删除。旧读模型含历史超长租期时，未修改的历史字段允许按迁移兼容规则保留，不得延长非法新承诺。错误 code 固定，Problem.params 仅可公开的字符串插值参数，前端转义，未知 code 显示双语通用错误与 requestId。所有 mutation 审计；GET 也检查资源与引用 ACL。

HTTP body 拒未知字段、重复 JSON key、NaN/Infinity、非法 UTF-8、超限、非规范整数；Go DTO 与 TS 类型由 M0 定稿合同生成。错误优先级：TLS/请求体资源上限→识别身份和上下文/CSRF→权限与资源可见性→解析 canonical request→查已授权幂等记录→新请求 CAS/业务校验→权威事务。幂等同 key 重试在重新认证/授权后先于新 CAS；同 key 不同 canonical payload/header/draft/CAS→409；重试若 session 已撤销先拒绝，不泄露历史结果。key 16–128 ASCII token，绑定 authenticated subject+method+canonical path（含资源 ID）+ tenant/管理域；请求 digest 覆盖标准化 query/JSON、artifact digest、草案 ID/version/CAS，不包括随请求更新的 CSRF/access token；JSON canonical 算法用 RFC8785 或经 M0 确认等价 deterministic encoder；要求 Go/TS 相同 golden vector，非规范数字拒绝。若已提交但响应丢失，读取原 command/result，禁止重新运行。保留幂等记录至少至相关命令/风险恢复窗口，清理不能允许旧高危命令再次生效；未知窗口保留或 tombstone。秘密只输出一次，不写幂等明文或审计，重放返回 409 SECRET_ALREADY_ISSUED。POST 创建/命令、预检按合同有 key；登录、MFA、注销为一次性认证上下文，不用普通命令 key。DELETE 无 POST key，CAS/资源状态定义结果，绝不重复副作用。

Job：pending→running→succeeded/failed/cancelled；commit outcome 未证实→reconciling（不能当失败重做）；权威已提交但分发/加载有失败→partial（committed、result+problem），经对账才变 succeeded 或维持 partial。failed/cancelled 仅证明未提交。202 必须 Location=/api/v2/jobs/{id} 且返回 job ID；job 与 command 关联，job 查询做对象权限。commit 事实以权威库为准，独立 worker 不得先写成功；重启扫描未完成 job，从 durable command/authority activation 对账。每次危险 job 进入提交前重验授权/session/MFA/fence/epoch/配置，撤销前未提交则拒绝，已提交不可取消；取消接口不在新目标清单，无必要不新增。错误结构 RFC9457；`contracts/operation-rules.json` 给出确定的错误码与处置。对于 503 超时/unknown 业务端应查询 job/command，不把 503 解释成必然未提交。

首次登录/MFA：`GET /auth/preflight` 仅签发短期 HttpOnly/Secure/SameSite preauth cookie 与绑定 CSRF；精确可信 Origin 验证，禁止 wildcard、转发头伪造；`POST /auth/login` 消费预认证上下文、验证密码；未注册 MFA→enroll_required；已有 MFA→mfa_pending；仅签发 challenge cookie（与正式 session 名称、密钥上下文/权限分离），返回新 CSRF；不颁发正式权限。`/auth/mfa/enroll` 只准 enroll_required、单次返回 secret/otpauth；重发拒绝、需显式重新开始挑战；`confirm` 验 OTP 成功后原子激活 MFA 并消费 challenge，颁发正式 session、旋转 cookie/CSRF；`verify` 仅 mfa_pending 成功发正式 session；`GET /auth/session` 仅自身有限状态，不等于其他资源授权。密码/MFA 失败限速、防用户名枚举；秘密字段不记录；恢复码消耗一次性；初次 bootstrap 本机受控 CLI/既有安全引导，不开放未认证远程管理。MFA 轮换、OIDC、已有恢复流程 M0 映射，未验证不新增绕过路径。

授权：用户创建只能 disabled，不接收密码，不可经 roleIds 越权；单独 provision 安全通道（复用经验证既有流程或本地 CLI 一次性开通，交付渠道须批准，禁止随意发邮件/日志明文），完成密码/MFA 才启用。角色变更、用户开通/禁用、token 发放/吊销、license install、fence、所有高危 prepare/execute 都要求人类正式 session+CSRF+近期 MFA+实时授权，禁止普通 Bearer；资源引用递归检查 scope。并发删除/禁用最后可恢复管理员必须串行约束，确保至少一个具备可验证恢复能力的管理员。默认 deny；token scopes 不得超过授予者权限和组织限制；外部授权缓存 ≤24h，撤销/时间不可信即拒高危，不停既有数据面。许可签名和离线恢复按旧 DEC，不能因为订阅到期锁死合法恢复。审计链本机可检测不保证抗 root，离机锚定实测。

Artifact：`POST /system/artifacts` application/octet-stream，X-Artifact-Kind、Content-Length、X-Content-SHA256；流式读取限制与 hash，先预留配额、无文件名路径，隔离 staging，校验长度/digest、fsync+seal 后返回 UUID；失败删除 staging。每种 kind 按最小权限（zone_import / ipam_import / backup / upgrade / fence_evidence / diagnostic），与 actor/管理域/对象绑定；客户端 ID 引用须在 execute 时再次检查 kind、digest、owner、seal、expiry；上传证据不是验证通过。默认 POC 上限 zone/ipam 32MiB、fence 16MiB、backup/upgrade/diagnostic 1GiB（OpenAPI 总上界），逐类再限制并测量；大型 DR 超过上限须专用受控本地恢复通道/ADR。上传、解包均有总解压字节/文件数/路径及压缩比防护；禁止 symlink/路径穿越与任意 URL SSRF。GET 内容最小权限 no-store，backup 加密；危险恢复必须使用经签名/校验的制品和正式 prepare/execute，任何上传文件不能直接执行。

### 6.2 UI/UX
继承 v0.25.1 已迁移的 TDesign Vue Next + Vue3/TS，复用真实路由、组件、token 与 i18n。不要再次换框架。信息架构：总览 / DNS / DHCP / IPAM / 发现与报表 / 集群 / 系统与安全 / 运维。主导航只显示有权限且已放行模块；实验功能显著标注，不制造假数据。支持中文/英文实时切换，时区切换，1440/1280/1024 桌面主用、768 平板查看、移动端可读且高危编辑支持性明确。表格分页、列设置、固定操作列；键盘操作、可见焦点、aria、错误关联、WCAG AA 对比度；避免颜色作为唯一状态。

页面结构：顶栏全局搜索（IP/MAC/FQDN/lease，按权限）、节点/版本/健康、通知、主题语言；面包屑+标题+主要动作，过滤区、数据表/卡片、空状态/加载/错误/无权限、可重试。表格行操作不堆叠 5 行，宽度适配中文和英文；不可访问操作禁用并说明。禁止仅 toast 声称发布成功，需 job receipt 与节点状态。表单提供字段含义、示例、默认值、范围、内联校验、跨字段错误、保存前 diff；服务端错误精确定位。批量操作逐项预检及结果；无危险操作默认选中。

总览必须呈现真实指标、查询量、缓存命中率、DNS 延迟、DHCP 池使用、冲突、近时事件、节点角色、配置 revision 和双水位。S1 显示 HA 未启用而非告警。HA 页面优先展示“DNS 双节点正常 / DHCP owner degraded / 潜在未复制承诺”三个独立状态；raw 64 位水位以字符串，fingerprint 短 hex+完整 tooltip；不可用显示未知不填 0。接管向导依 §4 prepare/execute，证据/风险不足时禁用执行；任何 retry 不可绕过 MFA。所有页面与功能/API 映射见 pages.csv；实际路由逐项映射，不要求重建旧页面。端到端验收：首次部署、创建网段/作用域/区、DNS 查询、关联排障、配置发布/回滚、失败重试、双语响应、权限隔离、H2 故障诊断、备份恢复。

**语言和时区（PL03/PL05，R1 必须交付）：**
- 全新安装默认 `zh-CN`（简体中文），完整支持 `en-US`；全局默认时区 `Asia/Shanghai`（本版设计值，可修改，UTC+08:00 的显示效果由 tzdb 决定）。不根据浏览器/OS 自动改默认。旧明确合法设置保留；缺失字段补默认，非法历史值报告并要求选择，不默默重写历史时刻。
- 管理员在 UI47 通过 `GET/PATCH /api/v2/system/presentation` 读 active/授权草案、使用 §2 草案 CAS/验证/发布修改全局默认；H2 仍走单 writer 和配置复制，不能另建配置写路径。`GET /api/v2/system/time-zones` 返回版本固定的 `tzdbVersion` 与规范标识目录；所有已认证用户有 PL05:read（草案仍需资源权限），仅授权管理员有 PL05:write。服务器内嵌同一 IANA tzdb 数据与目录（Go time/tzdata 或等价固定资产），前端使用同版本离线时区数据或调用服务器统一格式化/边界转换；禁止依赖 macOS/浏览器自动 tzdb 作为唯一权威。安装包含目录、版本、许可与离线使用资产。仅接受目录中规范 IANA 名或 UTC；拒绝 Local、CST、+08:00、路径及任意 POSIX 表达式。
- 用户可即时切换本浏览器语言/时区，偏好按稳定服务身份+用户 ID 在浏览器本地存储，退出不展示上一账号偏好；同账号同浏览器重启保留，换设备不保证同步，恢复默认清除覆盖。登录/初始化未认证默认中文，登录页语言切换仅本浏览器预认证上下文，不继承上一账号；登录后优先级为明确个人覆盖 > active 全局默认。个人覆盖不需管理员权限、不写服务端、不触发配置发布。切换无页面重载，所有已挂载表头/选项/验证规则依响应式 i18n 重算。语言目录键集合双向一致，缺键构建失败；所有菜单、页面、错误、状态、通知模板、帮助、空/加载状态和交付手册有中英文；不得翻译用户配置、域名、协议字段、原始日志。API 字段/错误 code 固定，UI 按 code+参数翻译，未知错误安全回退；不暴露内部异常。CLI 支持显式 `--lang zh-CN|en-US`（默认中文）、机器 JSON 不随语言变化。 时区目录及前端时间资产版本必须一致；若前端资产版本不匹配，统一使用服务器转换或明确显示 UTC 并警告，不静默使用错误本地规则。语言/时区变化不触发业务数据写入或旧租约重算。
- 权威时刻存 UTC（数据库既有整数 UTC 毫秒或经 ADR 验证的规范 UTC 类型），API 时间用 RFC3339 UTC `Z`；既有历史格式兼容迁移，拒绝无 offset 的接口时刻。DNS TTL/DHCP 租期/证书/MFA/许可/HA/限速/备份保留均用绝对时刻或单调 duration，显示时区不参与安全判定。UI 展示日期+24h时间+明确 offset（详情含 IANA zone），按 UTC 排序。时间范围为 `[start,end)`；按当地日历日分别转换日首与次日日首，不固定加24h。DST 缺失当地时刻拒绝；重复当地时刻必须明确 offset；从 UTC 到本地显示唯一。后台周期任务按 UTC 固定调度（显示时区变更不改任务触发时刻）；若将来支持当地日历调度须独立 ADR。CSV/报表包含 UTC 原值、显示值、offset 和 IANA zone（文件元数据或列），JSON 仍 UTC；导入无 offset 时要求明确 zone 及 DST 消歧。时钟不可信按 §3/4 阻止不安全动作，不以改时区修复。

### 6.3 安全与商业许可
生产管理 HTTPS 强制，默认仅管理网监听；初始化本地随机短期 bootstrap token，管理员设强密码+TOTP 后清理 bootstrap，未完成不开放管理网络。TLS1.3 优先、最低1.2仅兼容审查；证书轮换、过期告警；不使用示例默认密码/固定 key。密码 Argon2id（或原有经验证安全 KDF，迁移时重哈希）；MFA secret 加密存储；恢复码随机单次 hash，恢复与应急路径审计、限速；全管理员 MFA，高危再认证候选5分钟；OIDC R3 支持 PKCE、state、nonce、issuer/audience、映射 allowlist，外部身份失联不能绕过本地 MFA。LDAP 仅 LDAPS/StartTLS 经独立验收；安全管理员辅助恢复不增加隐式超管。

RBAC：superadmin（初始化/许可/恢复），security-admin（用户认证证书），ddi-admin（业务），dns-admin，dhcp-admin，ipam-admin，auditor，只读，service-account。每个 API deny-by-default，资源/站点/VRF ACL 后检查，避免 IDOR；敏感日志只授权，token scope+期限+来源；会话撤销/轮换/并发策略；服务账号不能代替危险恢复 MFA。限制登录暴力尝试、DNS/HTTP 资源滥用、XSS/CSRF/SQLi/SSRF、归档路径穿越、CSV 注入、恶意 DNS 报文；依赖漏洞扫描与 fuzz。

审计：登录/失败、认证策略、业务配置、版本发布、租约管理、角色/权限、许可、导入导出、恢复/接管，actor/request_id/UTC、对象、前后摘要（秘密脱敏）、结果、原因、关联 ID、hash chain。审计链可检测篡改，不声称本机 root 无法改；定期签名锚定到离机存储，独立验证。高危审计不可写即拒绝。可信撤销缓存有效期固定≤24h；过期拒绝依赖陈旧授权的高危管理动作，不能停既有 DNS/DHCP。时钟回拨不延长缓存；明确 fail-safe 的应急控制台，物理访问/离线应急密钥认证与记录，不能绕 fencing。

许可：离线独立发行端 Ed25519 签名，私钥从不进入服务；签名覆盖 product/version/edition/license_id/device或cluster绑定/entitlements/issued/expiry/grace/key_id；固定 canonical 编码与测试向量。校验公钥轮换、签名、绑定、时间、撤销；第三台拒绝加入；硬件替换需授权重绑定和审计。永久与订阅，30日宽限；到期只限制新商业特性和新增受限资源，不停原有 DNS/DHCP、续租、安全更新、必要恢复/复制/备份导出；不得因授权错误损坏数据。离线吊销策略与固定24h可信缓存需独立评审，许可发行端与普通账号隔离；密钥恢复沿用既有决策，法务/密码学验收前不发行。MIT 历史许可保留，第三方 SPDX/SBOM、notice、源代码披露义务审计；不得拷贝 GPL/专利实现。软件签名和升级防回滚单独 key，受控自动更新默认预检+维护窗口，不自动跨主版本/不可逆 schema。

浏览器 cookie 与 Bearer 同时出现拒绝歧义；角色/会话撤销实时核查，高危再认证候选5min、OIDC 失败不得绕过 MFA。所有请求 TLS/资源上限、可信 Origin/CSRF、scope 与资源校验遵从 §6.1。产品签名 key 与离线授权 key 独立，生产包禁止实验 fence/time/disk adapter；生产 profile 尝试启用测试开关必须拒绝。证书轮换与 pinned node identity 绑定，证书指纹不能永久等同 node ID。

## 7. 唯一 OrbStack 实验环境（RULE-07）
仅本机 macOS + OrbStack Docker 与 Linux machine。依赖获取和构建允许正常网络访问，实验阶段禁止外联；所有镜像固定 digest、工具记录版本；实验项目唯一 runId 和 ownership label，默认无发布端口、无外部网络、无 host network、无 privileged、无 Docker socket、无宿主敏感挂载。禁止触碰用户其他容器、卷和宿主防火墙；只允许针对本实验 namespace 的网络配置。不能因 `internal:true` 就判定安全：OrbStack unified bridge 可与 macOS 和 machine 互通。必须验证实际路由、接口、namespace inode、监听地址、IPv4/IPv6、Docker/OrbStack host 路径和防火墙规则。使用自有隔离 sentinel、受控负例和实验内抓包；不得广播到真实 LAN 或主动扫描办公网。证据不足先不启动 DHCP。实验容器启动默认 DHCP disabled；通过隔离收据后才显式启动；网络、容器身份、镜像、接口或策略改变立即撤销收据，停止相应 DHCP、重做预检。验收用例专门覆盖绕过预检启动及 stale receipt。
- 拓扑沿用五段管理/HA-A/HA-B/服务/客户端网。HA 进程只监听指定 HA 地址；mTLS 身份之外，业务/管理接口不开放复制端口。Proxy 不解密 TLS、不持有 owner token、不承担仲裁。用两向连接验证 A→B 和 B→A 的所有替代地址均无法直接复制；不能只断开一条代理连接而保持其他路径。relay 只转发 DHCP 报文，常规客户端单播续租/T1 测试需要可达 server-id：使用独立受限测试路由角色，只允许隔离网之间明确的测试目的 IP/端口，默认 DROP，禁外联、禁任意 NAT；该角色不替换 relay，不提供任何生产仲裁。无路由场景验证 T2 REBIND，不把 T1 失败认作 HA 自动切换。
- 真实 DHCP 客户端不得用 Docker IPAM 已分配地址冒充租约。使用仅网络控制容器内的 network namespace/veth/专用 L2 bridge（NET_ADMIN 仅授给此实验角色，经能力探测），客户端测试接口启动前 IPv4 无地址、IPv6 仅 link-local（关闭 RA/SLAAC 自动全局地址；IPv6 测试明确 fixture RA）；与受控服务/relay 接口连接；不改宿主网卡，不用 macvlan 接真实 LAN。Docker 管理 IP 与测试池不重叠；测试池不能被 Docker IPAM 静态分配。检查 DORA/IA_NA/IA_PD 抓包与客户端 `ip addr/route`、实际 lease 文件、服务端数据库三者一致。单独测 direct 与 relay；独立客户端和合成报文测试均要做。具体 namespace 创建由 M0 能力验证后实现；能力缺失切换同一 OrbStack 内等价隔离 Linux namespace，不允许纯 macOS、高位端口或模拟报文替代标准端口真实客户端。
- 两节点各自生成 node ID、实例 boot nonce、证书与数据卷；共享内核 boot_id 不能充当节点启动 nonce，容器重启/进程重启均生成新的随机实例 ID；镜像不预置节点私钥或已配对数据。systemd 在独立 machine 上验证，DHCP 默认禁用，若必须测试则重新通过同等 namespace 隔离。架构 amd64 与 arm64 都分别构建和真实启动，记录 ELF 和内核/程序架构；emulated 不算原生性能。若本机架构不支持运行某构件，BLOCKED_LOCAL，不以交叉编译替代。真实 BMC、物理围栏、独立硬件和实际掉电只能留生产轨。

- DNS：独立 BIND 或 Knot 做 AXFR/IXFR/NOTIFY/TSIG；Unbound 或本地权威树作为可控递归/转发 fixture，使用 dig/kdig、独立 DoH HTTP 客户端、独立 DoQ 客户端（实际可用工具经 M0 固定版本），验证真实握手、证书失败、缓存 TTL、DNSSEC 验证和签名链。不能拿自产客户端作为唯一互操作证据。测试 DNSSEC/IPv6/R3 的生产适用性按 §1；未宣称 GA 不代表可删实现要求。
- DHCPv4/v6：真实 Linux namespace 标准端口与 raw socket；真实 Linux DHCP 客户端/relay（根据可用发行版选择 dhclient、udhcpc、Kea relay 或等价独立工具，经版本核查），逐接口绑网卡。协议合成客户端覆盖恶意/边界报文，不代替独立客户端。v6 测 IA_NA/IA_PD、relay、续租、前缀冲突和 RA/默认路由边界；DHCPv6 不负责默认网关配置。断言 pcap、事务水位、租约状态、地址唯一性、DNS/IPAM 投影。必要时将独立客户端固定在同一 L2 网络并单独运行直接分配用例，再执行 relay 用例；不能同时启动未隔离的竞争 DHCP。
- 企业功能：本地 OIDC（例如 Keycloak，资源紧张时独立顺序启动）、受控 SMTP/webhook sink、Prometheus 实际抓取/告警接收器、SNMPv3 模拟设备；软件级互操作，不等于真实交换机/Windows/AD 认证。使用真实 TLS 测试 CA，不关闭证书校验。

### 故障注入机制与安全判定

| 故障 | 推荐实施 | 证据 |
|---|---|---|
| HA 单向/双向中断、半开、延迟、连接重置 | 专用 TCP proxy（自建或 Toxiproxy）+ 独立网络路径；丢包/乱序用经能力探测的 tc netem，只限实验 namespace | 双侧 pcap、时间线、Lease/Facts 水位及 DB |
| 主节点进程/容器死亡 | 实际 SIGKILL、容器 kill/restart，保留本地卷 | 客户端实际 ACK、重启后 durable 查询、无自动接管 |
| 旧主虚拟围栏 | 断开所有可服务的实验网或独立 namespace 默认拒绝；控制平面验证自动重启不能重新联入；持续验证实际报文不达 | 重启与恢复尝试、网络配置、pcap、MFA/epoch 事务 |
| 磁盘满、只读、EIO | 有界实验卷/配额或可用隔离 loop/tmpfs 设备；写入上限、超时、宿主剩余空间守卫；SQLite 真文件与进程故障点结合 | ENOSPC/EROFS/EIO、无新 ACK、完整日志、恢复校验 |
| ACK 时序 | 下列 failpoint 与次数；增加 commit 后发送前、发送结果未知、replica commit 后回执丢失的实际 wire 校验 | pcap 与 ACK attempt/commit 日志对齐 |
| 时间回拨/跳跃、过期 | 应用测试时钟或进程局部时间注入，不改共享内核/宿主时钟 | 真实程序与已持久化期限；不确定地址保护 |
| CPU/内存/FD 耗尽、查询日志洪峰 | 独立 cgroup 限额/FD 限额与有界生成器，只在实验容器；先预检能力 | 峰值、OOM/退出记录、队列/磁盘边界、恢复 |

代理只能做链路故障，TLS 载荷篡改应由测试 peer 构造无效签名/哈希/manifest，不用关闭 mTLS。不得以 TCP 连接成功或 proxy 标志证明有效围栏；必须证明所有旧主服务路径不可达、重启仍隔离，且接管经真实业务安全门。真实 BMC 无设备时只用 fixture 验证接口协议与异常处理，生产构件不可选择 fake provider。禁止以 guest stop、容器 kill 或注入 EIO 声称真实掉电或存储控制器耐久性通过。物理围栏、独立物理故障域、真实交换机 L2、供电/磁盘控制器、目标硬件性能仍留 PROD。

故障次数：before_commit、after_commit_before_ack、before_send、after_send_before_receipt、after_mirror_commit、before_snapshot_activate 每点固定 seed ≥20次局部 crash，另≥100次随机 kill；真实 SQLite 文件和 Linux 卷，恢复后抓包/commit/hold 对账。进程局部时钟注入，不改共享内核或宿主时间。运行真实构件；仅允许测试构建/独立 fixture 模拟围栏与设备 provider，生产构件拒绝测试开关。真实 BMC/SNMP 硬件、交换机、独立故障域及物理断电仅 G 轨。

预检与实际网络：读取本机 docker context、DOCKER_HOST/DOCKER_CONTEXT、Unix socket 归属及实际 daemon；禁止未经验证连接远程 daemon。开发准备阶段可拉镜像/依赖，锁 digest；实验阶段离线。使用 OrbStack 内受控 Linux namespace/veth/bridge，而非 Docker IPAM 给客户端分配测试地址。专用 network controller 与 renewal router 是唯一 NET_ADMIN 角色（确需 Linux 标准端口时服务进程按最小 NET_RAW/NET_BIND_SERVICE），与生产容器隔离。只允许明确内部 T1 路由，其他转发 DROP；不得用 host network/macvlan/宿主防火墙。隔离收据绑定拓扑、镜像、namespace inode、实例 nonce、规则摘要和运行 ID，变化即 fail closed。所有实验角色须验证 IPv4/IPv6、宿主、非实验接口及 HA 替代路径的负例；不主动探测真实 LAN。浏览器访问优先 runner；如本机必须映射管理端口，仅127.0.0.1高位端口，且实测 OrbStack 直连 IP/域名没有绕过 ACL；DNS/DHCP 不发布端口。每个容器使用唯一项目/卷/标签，禁止 docker prune 和清理他人资源。SQLite Linux named volume，不用 macOS bind mount 冒充生产 FS。systemd 独立 Linux machine；默认关闭 DHCP，标准端口实验仍须隔离收据。执行顺序：原生构建、隔离预检、单实例、双实例、互操作、故障、Linux 安装、性能长稳。

## 8. M0–M9、证据与开发完成（RULE-08）
阶段/依赖/产物以 `qa/mac-gates.json` 为准。M0：现仓基线、原 AGENTS、dirty tree、真实路由/表/迁移/权限/功能/页面/测试、历史合同（包括146项 V2.1.9-R1）、许可证来源、实验资源与能力探测。保存 path:line、执行命令、真实日志、复用/改造/新增/阻塞映射；不覆盖用户修改。已有测试断言不得删改。实际 API/数据库/协议最终合同经 M0/M1/M5 ADR 定稿；涉及数据损失、L0、许可、不兼容迁移需用户批准，否则安全默认、相关任务 BLOCKED_LOCAL。其他可逆工程细节由 AI 按证据自主 ADR 并测试。固定 POC 参数默认见 §2–6；实测不满足重审，不静默换栈。

开发执行：保存 taskId、规则/feature/API/test ID、依赖、代码路径、状态、命令、原始证据、阻塞与恢复命令；每任务先负例、改最小代码、单测+真实集成。先读取 Makefile；复用 `make verify`、前端 frozen lockfile/lint/typecheck/build、Go build/vet/test/race、真实浏览器；检查 lint 是否修改工作树。按仓库方式内嵌 UI。Linux amd64/arm64 分别构建并运行；纯 Go 经审计才 CGO_ENABLED=0；交叉构建只证明编译，仿真仅功能，不称原生性能。

目标命令（需要实现或映射，不是现有事实）：`make lab-preflight lab-up lab-test lab-interop lab-faults lab-linux lab-soak lab-report lab-down build-linux verify-local`。每个实验显式 RUN_ID，只操作自有资源，0=该命令适用测试通过，1=失败，2=环境阻塞；其他退出码失败。verify-local 默认不启动长稳/破坏性实验，M9 通过必须另执行。准备、启动、状态、停止、保存证据、清理分离；长稳运行由用户本机主动 runner 管理，AI 会话中断不冒充通过。

最低本地性能：10k lease、100k IPAM、DNS offered≥1000 QPS、DHCP completed durable ACK≥50/s、20并发 reader；健康与断链分别实测。权威/缓存 DNS p95≤5ms/p99≤15ms、非预期错误≤0.1%；DHCP ACK p95≤150ms/p99≤500ms；零重复分配、零观察 ACK 无 durable 记录。定义：发送时刻到接收匹配响应的单调时钟延迟；错误/超时/未完成计入 offered 分母，不能只取成功样本报告；同时列成功延迟与全请求超时截止值，未达通过门槛 FAIL；负查询的预期 NXDOMAIN 不计错误。M0 固定 seed/流量类别/命中率/测量窗口/超时/资源；R9-023 的强制最低负载与延迟/错误门槛不得修改，先15min smoke、2h混合，再连续72h S1、168h H2。正常长稳不混入预设故障批次；每≤60s采样，最大 gap≤120s，睡眠/中断/意外重启/缺口使本轮无效；wall+monotonic 与进程 nonce 对照；不拼接/加速。两画像原始证据可共享给多个等价子项，但各自断言与结果独立。不得降低最低画像或虚构结果；资源不足如实 BLOCKED_LOCAL。

V3.7 的555条父用例、818个子项原文保留；本版571条父用例、834个子项（含16项新增专项），并按 `qa/local-plan.json` 执行新增专项；所有历史用例来自 M0 盘点并在候选证据根生成额外计划，不修改设计包。原 G 轨测试条件仍保留，纯现场条件在本机验证拒绝逻辑/适用模拟，生产剩余登记，不能以模拟通过替代现场。`local-plan.json` 的 localAssertionOverrides 是唯一有效本地断言覆盖（原文保留、生产条件不降级），localMethodOverrides 是本地执行替代方法；例如 T056/T069 不要求真实断电或法务签章。labOnlySubcases 仅隔离预检，不要求产品已启动。所有 169 API 分正/负例、202 验最终权威副作用；51 UI 页真实浏览器与 API，覆盖默认/空/错误/loading/权限/窄屏/双语/真实提交；生产包无假数据、501不能算已实现。所有通用描述展开具体 fixture、实际命令、独立断言、原始证据，禁止一条 go test 或日志无断言覆盖整表。

收敛顺序唯一：冻结候选→M0–M8真实通过→M9交付件及逐用例测试（含商业矩阵预检）→生成除 reviewReport 外全部报告→独立复核绑定全部报告及结果摘要→运行证据检查器→最终判定 LOCAL_COMPLETE。R11-038 的本地断言按 localAssertionOverrides 仅检验商业预检材料与生产残余，不能要求自身、最终复核或最终 checker 已完成；原断言整体要求由最终判定执行。gateReport 中 M9 在复核前为 READY_FOR_REVIEW；最终 PASS 由复核及检查器通过导出，不回写已封存报告。失败或阻塞必须另存新版本的候选证据，不篡改封存文件。负例命令由测试 runner 检验预期非零/协议错误并输出断言，runner 自身 exit 0 才表示负例通过；不得把预期被拒绝的底层命令强改为 exit 0 或忽略失败。

最终候选绑定源码内容树、依赖锁、发行构件、设计清单；任何产品源码或构件变化重建候选，旧证据只归档。`tools/check_evidence.py` 校验结构、关联、哈希、计划覆盖、架构、历史用例、门禁和复核记录；不运行产品、不证明日志/签名真实。验收按 `qa/EVIDENCE.md`，独立复核真实原始日志和断言、实际 runner 执行、候选签名/迁移/升级/回滚、SBOM、安全扫描（无未修复可利用高危/严重漏洞）；全部 M 门禁与必需本地用例真实 PASS_LOCAL 才可 LOCAL_COMPLETE。生产审批仍单列。

**商业交付（本地候选与正式生产销售严格分离）：** `qa/commercial-delivery.csv` 为客户交付清单，引用本地真实用例、G轨认证与责任。M9 必须生成同候选的可安装构件（Linux amd64/arm64）、校验/签名及验签说明、SBOM（SPDX/CycloneDX）、第三方 notice、版本/构建来源、离线依赖、许可证发行端（独立开发测试密钥，不附私钥）、能力/版本矩阵、升级和回滚包、完整 DR 手册、配置迁移指南、双语管理员/安装/故障诊断手册、开放 API 说明、验收记录、风险和已知限制、漏洞披露和支持流程草案。用干净 OrbStack Linux machine 按客户手册离线安装、升级、完整恢复并收集独立证据；不得只交源码/演示页面。S1/H2/R3 功能逐项标记，不把实验/未验收功能当正式卖点。

安全放行：扫描 Go/前端/镜像/构建依赖与秘密、实际认证授权/协议攻击负例；无未修复可利用严重/高危漏洞；无法取得可信漏洞数据或关键测试未通过为 BLOCKED_LOCAL，不以风险豁免替代强制本地验收。客户交付材料不得包含密钥、原始敏感客户数据、实验凭据、未经批准的真实许可。备份明确区分业务配置与完整 DR（IAM、MFA 加密材料、许可、审计、权威 lease/hold/epoch、配置及必要密钥），使用加密一致性备份、清单、恢复演练；恢复默认数据面禁用，验证唯一 owner 后才可服务。数据出境/隐私/等保等合规需按客户/地区确认，不能自称通过认证。

`LOCAL_COMPLETE` 是软件研发与本地可交付候选状态，不是 GA 或允许生产部署。正式商业 GA 仍需 G轨真实目标硬件、真实物理围栏/断电、实际网络兼容、生产容量/恢复指标、发行密钥与法务/合同批准。商业条款（价格、SLA、RTO/RPO、支持期限和响应承诺）由实际经营/客户合同审批确定，文档不虚构承诺。发布前明确交付版本/能力、授权、部署边界、备份和维护责任、验收签字、售后及安全更新流程；未审批标 DEFERRED_EXTERNAL，不能以缺现场条件阻塞独立本地研发，也不能把它们计为通过。禁止未经授权发布或出售候选。

## 9. 待定 ADR 与参考资料（RULE-09）
|决策|何时锁定|阻塞条件|
|---|---|---|
|真实现有 route/DTO/schema、历史测试 union|M0|不明兼容性、未取得历史原件；独立任务继续|
|SQLite 分库、旧权威 WAL/迁移、FULL/连接策略|M1|唯一 authority、断电模拟及迁移 POC 不满足；不暗换 MySQL|
|递归引擎、缓存资源、DNSSEC 算法|M3|独立互操作/资源预算失败再审 Unbound 独立进程|
|持续 owner proof、可执行 fence provider|M4|真实安全前提不能证实则不允许接管；本地模拟与生产 provider 分离|
|gRPC proto 字段、wire major、事件 payload catalog、receipt/snapshot 签名/轮换、frame 限制|M5|对账、golden vectors、独立测试；不得自造兼容声明|
|API /v2 对账、RBAC matrix、MFA/验证 TTL、canonical JSON、artifact 上限|M6|现有兼容、Go/TS向量、安全负例|
|CPU/内存/磁盘容量、实际日志保留与生产 SLA|M8 / PROD|固定本地最低画像，生产硬件另认证|
|商业许可、签名、实际生产发布|G9|法务与实际审批，仅本地候选不阻塞|

ADR 格式：ID、问题、规则 ID、现代码证据、候选方案、决定/负责人、兼容与安全影响、测试、阻塞和恢复。未决事项不能写成正式 SLA，也不能作为放弃本地可实现任务的理由。

- 用户历史设计：GoDDI_Enterprise_V2.1.9-R1_完整开发文档.pdf（2026-11-02），第1–16页相关冻结决策、审计、协议和数据模型；旧 30 页文档与原机器合同仍应在 M0 复核。现包不直接打包旧 PDF。
- 最新观察： https://github.com/jincaiw/GoDDI/commit/19a4c15ff67dfb926fbc0cea905ed3b21475fee1 ; https://github.com/jincaiw/GoDDI/tree/19a4c15ff67dfb926fbc0cea905ed3b21475fee1 。读取 README.zh-CN.md、go.mod、web-admin/package.json、internal/database/database.go、internal/dhcp/ha/state.go。未运行仓库；commit 报告不等同本次实测。
- Technitium： https://technitium.com/dns/ ; https://technitium.com/dns/help.html ; https://blog.technitium.com/2026/04/technitium-dns-server-v15-released.html ; https://github.com/TechnitiumSoftware/DnsServer 。借鉴 Web 向导、DNS/DHCP/诊断、API、策略，不复制 GPL 代码，不把 DNS cluster 当 DHCP HA 证明。
- Infoblox NIOS： https://www.infoblox.com/products/nios/ ; https://www.infoblox.com/products/ddi/ 。对标统一 DDI、资产可见、自动化与审计；不复刻专利 Grid，不承诺全球规模或相同 SLA。
- RFC： https://www.rfc-editor.org/rfc/rfc1035 ; RFC1034,1982,1995,2131,2132,2136,2308,4033-4035,4701-4703,5936,7766,7858,8484,8767,8945,9000,9250,9457；DHCPv6 https://www.rfc-editor.org/rfc/rfc9915.html （取代8415）；TSIG https://www.rfc-editor.org/rfc/rfc8945.html 。RFC8156 若未实现对应 wire 不宣称兼容。正式实施逐项确认适用/更新 RFC 与 errata。
- SQLite： https://www.sqlite.org/wal.html ; https://www.sqlite.org/pragma.html ; https://www.sqlite.org/backup.html 。
- OpenAPI 3.1： https://spec.openapis.org/oas/v3.1.0 ; JSON Schema 2020-12。

本轮补充核对：SQLite WAL 跨 ATTACH 原子性限制与 synchronous FULL： https://www.sqlite.org/wal.html 与 https://www.sqlite.org/pragma.html ；RFC 8767 stale/签名期限 https://www.rfc-editor.org/rfc/rfc8767.html ；RFC 9915 DHCPv6 https://www.rfc-editor.org/rfc/rfc9915.html ；RFC 9364 DNSSEC BCP https://www.rfc-editor.org/info/rfc9364/ ；Infoblox Universal DDI 文档 https://docs.infoblox.com/space/BloxOneDDI/186778208/Getting%2BStarted%2Bwith%2BUniversal%2BDDI 。


补充标准来源（本轮复核）：[RFC 2181](https://www.rfc-editor.org/rfc/rfc2181.html) RRset TTL；[RFC 9460](https://www.rfc-editor.org/rfc/rfc9460.html) SVCB/HTTPS；[RFC 2131](https://www.rfc-editor.org/rfc/rfc2131.html) DHCP 状态与 server identifier；[IANA TZDB](https://www.iana.org/time-zones) 时区数据；RFC3339、RFC3597、RFC2317、RFC9110、RFC8785、RFC9520；[SQLite conflict](https://www.sqlite.org/lang_conflict.html)、[OrbStack architecture](https://docs.orbstack.dev/architecture)、[OrbStack network](https://docs.orbstack.dev/docker/network)。实施时检查适用 errata；本版新增字段为目标合同，仍须 M0 兼容映射及真实测试。
