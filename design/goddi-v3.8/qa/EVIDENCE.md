# 本地证据合同 V3.8（RULE-08 的文件格式）
`python3 tools/check_evidence.py <immutable-candidate-root> index.json`；非零不允许完成。结构通过仅 EVIDENCE_COVERAGE_OK。实际 runner 必须执行命令、记录观察及原始日志；独立复核人阅读真实产物，不得由执行人自签或伪造身份。单机可由用户/独立审查流程完成，不要求第二台机器。

统一引用 `{path,sha256}`：相对候选根，禁止空段、`.`/`..`、symlink、hardlink；SHA256 小写64 hex；只接受普通文件。证据根收敛前封存，校验期间禁止并发修改；不能以检查器代替签名验证或可信执行。JSON 禁重复 key、NaN/Infinity。`canonical` = Python json.dumps(sort_keys=True,separators=(',',':'),ensure_ascii=False,allow_nan=False) UTF-8；对候选元数据与历史 ID 适用，不是 HA wire 编码。

## 索引
- `version:"3.8-READY"`, `scope:"LOCAL_ONLY"`, `designSha256` 为设计 MANIFEST 文件字节 SHA256（检查器逐文件复核）、`candidateSha256`。
- `candidateManifest`,`historyInventory`,`gateReport`,`productionResidual`,`sbom`,`migrationReport`,`securityReport`,`candidateSignatures`,`commercialReport`,`reviewReport`：文件引用。`results`：独立 result 文件引用数组。禁止同一报告/摘要冒充其他类别。
- candidate manifest: `profile:"MAC_LAB"`, `designSha256`, `sourceInventory`（引用 JSON 对象，键为仓库相对文件路径，值为文件内容 SHA256，含实际 dirty 文件、依赖锁、构建配置，排除证据/临时文件；真实路径由 runner 独立核对；拒绝绝对/上级/空段/反斜杠/控制字符及 NFC+casefold 冲突），`sourceTreeSha256`=该对象 canonical SHA256，`historyInventory` 与索引完全相同，`binaries:[{arch:"amd64",artifact:引用},{arch:"arm64",artifact:引用}]` 为实际 Linux ELF 发行构件，`candidateSha256` 为其余所有字段 canonical SHA256。
- M0 历史扩展文件是数组，每行 `source,originalId,sourceArtifact,gate,environment,targetArch,assertion,metrics`。source 规范化为唯一来源标识，originalId 原样；sourceArtifact 引用真实历史测试/合同快照；gate M0–M9；environment native/container/guest；targetArch any/amd64/arm64；assertion 为原测试的完整验收含义；metrics 为 min/max 方向的实数门槛。每行产生 `LEGACY::`+SHA256(canonical([source,originalId]))，必须独立提交结果。允许多个 case 共用原始日志但不得删减断言。用户历史146项与现仓测试缺口必须由 M0 独立审查，检查器不保证 inventory 穷尽；不改动设计包来添加用例。纯现场历史条目在本地验证等价逻辑/拒绝条件并保存原生产剩余；不要伪造现场条件。

## 每个结果
遵循 `evidence.schema.json`。`subcaseId` 对应 `local-plan.json` 或上述 LEGACY ID；`assertion.expected` 等于计划的 assertion，observed 为真实断言值；fixture 具体测试/数据路径；commands argv、exitCode、output（负例记录断言 runner 的退出值0，底层预期非零及实际错误保留在原始日志中）；artifacts 为原始 pcap/数据库快照/日志等；metrics 使用实测值（不是复制阈值）。Linux runtime 必须以实际启动的发行 binary 摘要填 `executedBinarySha256`，对应目标架构；构建子项为 cross_build/null。native 其他非发行运行可 null。workloadProfile=S1/H2/R3/not_applicable；长稳子项按计划固定 S1/H2，不可串用。
runManifest 含 `runId,candidateSha256,profile,environment,targetArch,workloadProfile,executedBinarySha256,runtimeOS,operator,toolVersions`；Linux 另含 `orbStackVersion,imageDigests,isolationReceipt`（引用实际隔离收据）。同 runId 只能绑定一个 manifest；记录资源/seed/起止 wall+monotonic、实例 nonce、镜像摘要、构件来源；Linux 实际进程 binary hash 由 runner 从运行环境读取，独立复核，不能仅复制候选声明。未通过用例保存在任务台账，不进入最终 pass index。

## 报告
各 JSON 含 `kind`（与 index 字段同名）、`candidateSha256,designSha256,attachments`（至少一份真实原始附件引用）。gateReport 增 `gates`（M0–M8 PASS_LOCAL，M9 READY_FOR_REVIEW；最终 PASS 由封存后复核与检查器导出）；migrationReport/securityReport/candidateSignatures/sbom 增 `status:PASS_LOCAL` 及实际报告附件；productionResidual 增 `items`，逐项包含非空 condition、gap、status=DEFERRED_EXTERNAL；reviewReport 增 `reviewer`（非任何执行 operator）、`decision:PASS_LOCAL`、`resultDigests`（全部固定+历史 case ID 到各自 result 文件 SHA256）；另增 `reviewedReportDigests`（除 reviewReport 自身外，索引内所有报告名→SHA256 精确映射）；附件包含具体复核记录。独立复核检查实际签名、公钥信任链、真实日志、历史完整性、架构/镜像执行、实际指标计算、网络隔离、未修复缺陷与合法授权。字符串 reviewer 和文件哈希并非身份认证；不得声称检查器已验证证据真实性。若无法独立复核则 BLOCKED_LOCAL，不假装已完成。

`commercialReport` 增 `status:PASS_LOCAL`、`items`（键为 CD01–CD11，每值严格包含 `localStatus:PASS_LOCAL,productionStatus:DEFERRED_EXTERNAL,resultDigests,attachments`）。resultDigests 精确映射交付清单所列父用例全部子项到对应 result 摘要；attachments 为客户实际交付件（非只有测试结果）。reviewReport 增 `commercialReportSha256`，绑定独立复核的商业交付报告。此检查仅证明结构及完整性，不认证文件内容或商业 GA。

执行裁决：`localAssertionOverrides` 的值优先作为 `assertion.expected`，原子项断言仍保留以追溯生产要求；`localMethodOverrides` 确定本地替代方法。`labOnlySubcases` 为启动前隔离预检，`executedBinarySha256=null`，不得宣称已运行产品；仍记录实际 Linux 环境和拒绝/通过的隔离收据。其他 Linux 子项须绑定实际候选 binary，并记录 `runtimeProgramArch`、`hostArch`、`executionMode`；imageDigests 为镜像名→`sha256:<64hex>` 字典。构建子项另记录 `builtBinarySha256`，与对应发行构件一致。历史 runtime 子项不得以构建或参考模型代替。
