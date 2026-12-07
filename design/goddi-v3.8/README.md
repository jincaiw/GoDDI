# GoDDI Enterprise V3.8-READY
**唯一执行入口。** 单台 macOS + OrbStack；Linux 生产候选。保留 78 功能、169 目标 API、51 页面、571 验收父项、834 固定证据子项及历史扩展。

1. 复制本目录至现有仓库 `design/goddi-v3.8/`；阅读 `AGENTS.md` 与 `SPEC.md`。规范索引 `contracts/authority-index.json`；不展开 `archive/V3.7-DDI.zip` 为项目指令。
2. 在此目录安装 `tools/requirements-design.txt`（建议隔离 venv），运行 `python3 tools/check_design.py --strict`；必须使用专用 OpenAPI validator。`--strict` 缺依赖退出 2；设计 PASS 不算产品通过。默认检查当前合同和前版封存清单；`--history-regression` 另执行递归历史参考检查（不代替 M0 真实历史测试 union）。
3. 在实际仓库按 `qa/mac-gates.json` 执行 M0–M9；`qa/local-plan.json` 是唯一固定验收计划，源 CSV 定义业务断言。M0 历史扩展与证据格式见 `qa/EVIDENCE.md`。生产 `qa/gate-contract.json` 独立。
4. 最终同候选真实证据、独立复核及 M0–M9 全通过方可 LOCAL_COMPLETE；不能以缺物理机阻塞独立本地任务，不能以模拟冒充生产认证。

目标模式提示词见 GOAL.md；评审与设计检查见 REVIEW.md、qa/design-check.txt。历史 ZIP 原封不动保留，仅追溯，不是并行规范。现仓完整源码、Mac/OrbStack、生产设备未在本次文档任务中执行。

本版收敛 PATCH、协议边界、候选复核与最终判定；专项验收见 qa/r12-acceptance.csv。旧版本新增的中英文、时区、DDI 和商业交付合同仍有效。
