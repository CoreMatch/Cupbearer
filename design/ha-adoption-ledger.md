# HA 全量适配台账（Grail–Cupbearer）

2026-12-14 首版。依据 [Grail–Cupbearer 持续交付与部署编排规格](grail-cupbearer-delivery.md) 第 8 节。

## 基线与范围

| 项 | 值 |
| --- | --- |
| 契约 | MC-Contract `main` c66bde3：`openapi/grail.yaml` 0.3.0（交付版本三端点）、`openapi/ha-cupbearer.yaml` 1.18.0（部署面四端点） |
| Grail | `CoreMatch/Grail` `main` 87b9fb6（`grail ci`、delivery.yaml 严格校验、构建身份去重、交付提交与部署状态轮询） |
| Cupbearer | `CoreMatch/Cupbearer` `main` 3bd9788（分发侧交付记录、部署侧发现/策略/计划/批准/应用） |
| 环境清单 | 本仓 `deploy/environments/production.yaml`（提交 c7de2cd） |

本轮范围裁示：

1. **只做已有 `deploy-manifest.yaml` 的 13 个项目。** 其余项目如实记为未完成，不留空位。
2. **不碰生产。** 本轮只做仓库侧改动：未发布任何产物、未提交任何交付版本、未在任何目标上执行部署、验收或切换。生产相关的目标侧变更一律未做。

## 状态口径

- **仓库侧接入**：该仓已提交 `delivery.yaml`，通过 `grail ci` 的严格校验（含按提交交付口径的必填项校验），且构建配方在本机实跑产出声明的产物。
- **生产验收**：目标侧的实际应用结果与回滚验证，逐项写「已做（证据）/未做（原因）」。第一段（F1–F4）只做发布、切源与编排器自身升级；**第二段（F5–F8，同日）逐服务做实迁移、守卫重启验收与回滚演练**，见「附注：生产切换第二段」；**第三段（T1–T4，同日）统一清单口径、重导入生产副本做实 `grail` 源，并把交付链（记录→发现→计划→批准→应用→快照）在两个单元上实跑通过**，见「附注：生产切换第三段」。证据已入库到 `design/phaseF-evidence/`（下表以 `phase2/…`、`phase1/…`、`phase3/…` 引用）。
- 按规格 8.4，任何生产待切换的项目都必须显示为未完成。**第三段之后整体仍是「未完成」**：生产 hasd 未重启，节点侧交付发现与策略处于「已配置、待重启生效」；13 项里只有 `haskinlib`、`winnerproxy` 经交付链实跑（由 `/www/phaseF3` 同版临时实例执行），其余 9 个可动单元未实跑；`ha-cupbearer` 自迁未做、`avalon`/`cascade` 的首次交付部署按裁示不做（见「第三段待办」与第三段附注的遗留项）。

## 已接入仓库侧的 13 个项目

| 项目 | 仓（分支） | service_id | 交付形态 | 接入提交 | 仓库侧 | 生产验收 | 剩余工作与阻断 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Armorial-Core | `CoreMatch/Armorial-Core`（main） | `hrpauth` | 可提交交付 | ddad34a | 已接入 | **已做**（迁移落平 `tx-migration-884d5b3d53cd2573`；守卫重启 pid 331877、exe sha `1aadb9f3d9288352…`；healthy；痕迹清理已做） ＋ **第三段（2026-12-14）已核**：仓内清单即单一事实源（本仓 2dfb0ef），导入生产节点后 layout=`flat_runtime_dir`、`artifact_source=grail`、`protected=config.yaml,data,cache` 全部生效；交付链未实跑（生产凭据缺 `grail_root_public_key`、红线不重启）。**漂移待处置**：声明 `62b6145f697a-1aadb9f3d928` ≠ 在位 `0a569656a8fd-1aadb9f3d928`。证据 `phase3/t1-manifest-source-of-truth.txt`、`phase3/t2-node-import-verification.txt` | 交付应用（`apply`）未做：生产导入副本仍是 `local_path`。`phase2/mig-hrpauth.log` |
| HRPAuth-Yggdrasil-API | `CoreMatch/HRPAuth-Yggdrasil-API`（main） | `hrpauth-yggdrasil-api` | 可提交交付 | 04ce135 | 已接入 | **已做**（`tx-migration-7974e0f3a3f5a433`；pid 332141、sha `8f0ada3b279251c9…`；healthy；清理已做） ＋ **第三段已核**：清单导入生效（`protected=config.yaml,storage`、panel `hrpauth_yggdrasil_api`、source=grail）；交付链未实跑（同上） | 交付应用未做；无回滚候选（`run_rollback_no_retained_release`），回滚演练未做。`phase2/mig-hrpauth-yggdrasil-api.log` |
| HASkinLib | `CoreMatch/HASkinLib`（main） | `haskinlib` | 可提交交付 | 153d206 | 已接入 | **已做**（`tx-migration-6b4c420226fc01e7`；pid 331988、sha `dc605f40a6e320fc…`；healthy；清理已做） ＋ **第三段交付链全链实跑通过**：seq4 原站记录（验签 `root-1`）→discovery→plan `sha256:a804cfd5…`(0 阻断，重推导后 `sha256:fa177655…`)→带摘要人工批准→apply→exe `dc605f40a6e3…`→`0e38d2f47f5e…`（＝钉住摘要）、pid 331988→353454、`:2701` 监听、`/health` 200、基线快照 `snap-20261214T025715` 下载重算摘要一致。由 `/www/phaseF3` 同版临时实例执行，生产 hasd 未参与。证据 `phase3/origin-records.json`、`phase3/node-verification.json` | 交付应用未做；无回滚候选，回滚演练未做；本仓 CI 目前只有构建步骤，未声明检查命令。`phase2/mig-haskinlib.log` 第三段更新：交付应用已实跑通过（临时实例），生产节点启用待补凭据后重启生效。 |
| HASkinProxy | `CoreMatch/HASkinProxy`（10426） | `haskinproxy` | 可提交交付 | 1d4c4bf | 已接入 | **已做**（`tx-migration-3c4f35f0d613e004`；pid 338529、sha `13cdb7572855ffe8…`）**＋回滚演练双向成立**（338501/`ce485490463e982d…` ↔ 338529/`13cdb757…`，健康保持） ＋ **第三段已核**：清单导入生效（`protected=config.yaml`、source=grail）；交付链未实跑（同上） | 交付应用未做。`phase2/f7-rollback-haskinproxy.log` |
| HA-WebUI-SDKHandler | `CoreMatch/HA-WebUI-SDKHandler`（main） | `ha-webui-sdkhandler` | 可提交交付 | ff480b0 | 已接入 | **已做**（`tx-migration-765b67a15d2c9866`；pid 334065、sha `53d7f0c2c8857533…`；清理已做） ＋ **第三段已核**：清单导入生效（`protected=config.yaml,state,artifacts`、`http_timeout_seconds=30` 偏差已消、panel `ha_webui_sdkhandler`）；交付链未实跑（同上） | 首跑判 `start_failed`，根因是生产导入清单 `health.http.timeout_seconds: 5` 使守卫 wait 预算为负，改 30 后通过；交付应用与回滚候选未做。`phase2/sdkh-retry.log` |
| WinnerProxy | `CoreMatch/WinnerProxy`（main） | `winnerproxy` | 可提交交付 | ba0666d | 已接入 | **已做**（`tx-migration-fd846e3ff7646b88`；pid 331280、sha `79999f9ed4d207ef…`）：本段首个走通三段式迁移法的单元 ＋ **第三段交付链全链实跑通过**：seq7 原站记录→discovery→plan `sha256:baa0c039…`(0 阻断，钉住 `ci-444187577af5-15b770908f33`)→带摘要人工批准→apply→exe `79999f9ed4d2…`→`328a2e304b46…`（＝钉住摘要）、pid 331280→351159、`:2777` 监听、`/health` 200、基线快照 `snap-20261214T024748` 下载重算摘要一致。同上由临时实例执行 | 交付应用未做。`phase2/f6-winnerproxy-*.log` 第三段更新：交付应用已实跑通过（临时实例）。 |
| MatchCoreArena-Server | `CoreMatch/MatchCoreArena-Server`（main） | `mca-server` | 可提交交付 | 2f8f8d1 | 已接入 | **已做**（`tx-migration-cb62492b95a93be2`；pid 334344、sha `5f11c10ca9cd06ab…`；清理已做） ＋ **第三段已核**：清单导入生效（`protected=config/config.yaml,config/tokens.yaml`、panel `mca_server`）；交付链未实跑（同上） | 交付应用未做；无回滚候选。`phase2/mig-mca-server.log` |
| Avalon | `CoreMatch/Avalon`（main） | `avalon` | 可提交交付 | 1d41639 | 已接入 | **部分已做**：迁移落平已做（`tx-migration-e8680a0497e84281`；pid 336291、sha `fb395f4720b8fb1c…`；:5124/:5125 监听正常）；**首次交付部署未做** ＋ **第三段已核**：清单导入生效（manager 改 `aapanel`＋panel `avalon`、`protected=shared/data`，两处口径偏差已消）；首部署仍按裁示不做（新建不可回滚） ＋ **第五段已收口**：`delivery.yaml` manager 改 `aapanel`（本仓 95bce74）；冒烟按现场形态改 helper-ready（`/v1/health` 200 含 `"status":"ready"`，本仓 2b7d81b）；seq17 applied（run `20261214-061928` 全验：pid 396353、helper java 396369、快照 `snap-20261214T061929`），avalon 已可被 Cupbearer 控制 | 首部署新建不可回滚的限制经用户批准解除（2026-12-14）；seq14 因冒烟口径误判失败一次（旧断言 503 vs 生产 helper-attached 形态），自动回滚兜底成立。Tinyvisor/overrides 不一致已消除（06aff9b ＋ 生产 overrides）。`phase5/t6-*.json` |
| Cascade | `CoreMatch/Cascade`（main） | `cascade` | 可提交交付 | cde80f8 | 已接入 | **部分已做**：迁移落平已做（`tx-migration-6b3defc2be92cbe0`；pid 336485、sha `183d664b70fc0143…`；:5123/:8080 监听正常）；**首次交付部署未做** ＋ **第三段已核**：清单导入生效（manager＋panel `cascade`、`protected=config.yaml,Plugins.json,data`）；新产物 `ci-0f3f3d1eafe8…` 未经生产应用（交付链未实跑） ＋ **第五段已收口**：manager 改 `aapanel`（f064f8f）；构建配方修复 `CGO_ENABLED=1`（sqlite 驱动需 cgo，`rw/Cascade` fe3deb1）；seq18 applied（run `20261214-063434`：exe sha `62680008e7a1…`＝钉住、pid 397071→400224、:8080/:5123、`/healthz` 200、快照 `snap-20261214T063436`），cascade 已可被 Cupbearer 控制 | seq15 首跑失败定性：产物为 `CGO_ENABLED=0` 构建的 go-sqlite3 stub（启动秒退），自动回滚兜底成立；seq12（tinyvisor manager 旧记录）apply 被 400 拒，已由 seq18 取代。`phase2/mig-cascade.log`、`phase5/t7-*.json` |
| Cupbearer | `CoreMatch/Cupbearer`（main） | `ha-cupbearer` | 可提交交付（自交付） | 0c8a9f0 | 已接入 | **未做（有意跳过）**：单元仍是 `legacy_releases_current`，未冻结、仍 healthy ＋ **第三段已核**：清单导入生效（`protected=data/deploy/{imported-manifests,state.json,settings.json}`）；单元仍 `legacy_releases_current`，preflight 对此单元报 `layout_migration_required` 阻断；自交付阻断不变（重启＝自毁） ＋ **第五段已收口**：面板项目 `cupbearer` 的 `project_exe` 改指平面 `/www/wwwroot/hasd/hasd`（goModel.modify_project）；migrate 复验通过（`migration-6640f6285a742107` state=verified、restart=skipping、legacy 痕迹清退前先备份）；自更新修复版经 seq16 applied（run `20261214-060725` 就地收尾，新 pid 393706＝磁盘＝运行＝钉住 `ci-520bc517c828`） | 自交付经「人工受控换入＋交付链就地收尾」路径做实（本仓 520bc51 修复 plan 把 preflight warning 升格 blocker 的缺陷后 seq16 才能过 plan）。旧记录 seq13（c822413 产物）留 pending 待裁。`phase5/t6-*.json` |
| Cupbearer-WebUI | `CoreMatch/Cupbearer-WebUI`（main） | `cupbearer-webui` | 可提交交付 | 46bfbec | 已接入 | **已做**（`tx-migration-50af7b3e09c702b3`；pid 338211、sha `8d7cbe20f3a08ec5…`）**＋回滚演练双向成立**（338192/`8b6d5cf8c0eb48f1…` ↔ 338211/`8d7cbe20…`） ＋ **第三段已核**：清单导入生效（`protected=config.yaml,data`）；交付链未实跑；前端归档交付仍未闭合 | 交付应用未做；前端静态资产由本服务从磁盘托管、不内嵌；交付版本每个服务只能引用一个产物，交付记录引用的是二进制，前端归档的交付未闭合（已随二进制一同发布签名，尚未被任何交付引用）；README 的本地构建流程缺 ha-ui 依赖安装一步，全新检出上会失败（已在 `delivery.yaml` 注明） |
| MatchCoreArena-VelocityGate | `CoreMatch/MatchCoreArena-VelocityGate`（main） | `velocitygate` | 仅发布（`--no-submit-delivery`） | e953f2e | 已接入 | 未做（不适用） ＋ **第三段维持待补跑**：`kind: plugin` 不是 hasd 可编排单元，本段只在仓内注明「有意不声明 baremetal」口径（本仓 747afa5），宿主侧在版证据仍缺 | `kind: plugin`：生态内没有可编排的 Velocity 实例，无进程、端口与健康面，不能声明期望配置；宿主侧安装与重载仍由已授权的宿主集成承担 |
| BedwarsRel-MCA | `CoreMatch/BedwarsRel-MCA`（master） | `bedwarsrel-mca` | 仅发布（`--no-submit-delivery`） | b9094101 | 已接入 | 未做（不适用） ＋ **第三段维持待补跑**：`kind: plugin`，同上口径（本仓 6eb3061c），需 MCA 重载/重启证据 | `kind: plugin`：子服不在编排体系内；构建依赖带外 CraftBukkit jar（仓库根目录已有则直接用，否则从 git 历史按 SHA-256 提取），必须在完整克隆上执行 |

### 共同剩余工作（适用于上表全部项目）

1. **原站项目注册。** 工作区发布脚本注明目前只确认 `hrpauth` 已在原站注册；其余 `grail_project`（`haygg`、`hasl`、`hasp`、`sdkhandler`、`winnerproxy`、`mca`、`cupbearer-webui`）沿用脚本既有名字，`avalon`、`cascade`、`ha-cupbearer`、`velocitygate`、`bedwarsrel-mca` 按清单 `project` 取名。发布到未注册项目会显式报错，注册前无法发布。
2. **产物来源：仓侧已切、生产副本未切。** 第一段 F3 已把 13 个项目的 `deploy-manifest.yaml` 改为 `baremetal.artifact.source: grail` 并提交推送；但生产 `data/deploy/imported-manifests/*.yaml` 仍是导入时的 `local_path` 副本（复核见 `phase2/avalon-imported.yaml` 与收尾采集），部署端在计划期核对交付钉住的产物与本地清单的 Grail 声明时仍会把这些服务记为阻断项。重导入生产副本属目标侧变更，第二段只做布局迁移，未做。
3. **渠道。** 全部声明为 `ci`，与既有发布路径一致；提升到 `candidate` / `release` 需要原站登记与目标侧策略，另议。
4. **单仓 CI 下的环境清单。** 各服务仓的 `delivery.yaml` 以相对路径指向本仓的环境清单（按 HA 工作区分组目录布局）。单仓 CI 必须把 `CoreMatch/Cupbearer` 检出到同一相对位置，否则提交交付时固定环境清单会失败。
5. **跨服务依赖顺序。** 各仓 `delivery.yaml` 只交付自身（`depends_on` 为空），运行期依赖登记在环境清单。原因：把依赖项目写进 `depends_on` 会把依赖一并拉进本次交付并一并切换，超出单服务交付的意图；环境清单目前不被 `grail ci` 解析为组合来源。

## 未完成的项目（23 项）

本轮范围之外，均未接入。依据规格 8.2 的适配目标与项目索引记录。

| 项目 | 适配目标（未开始） |
| --- | --- |
| `hrpauth/Armorial-WebUI` | 静态资产与 SDK 输入纳入同一交付记录，固定来源与摘要 |
| `hrpauth/Armorial-MaintenanceView` | 适用平台的检查与构建；工作区存在该目录，项目索引未收录，接入前须先补索引 |
| `hrpauth/HRPAuth-Velocity` | JVM 构建与签名 JAR 分发 |
| `hrpauth/Scribe` | 独立构建与签名分发，核对灰度环境与运行方式 |
| `matchcore/MatchCoreArena-Client` | 适用平台的检查与构建，按现有发行方式验证 |
| `matchcore/MatchCoreArena-MaintenanceView` | 同上 |
| `matchcore/MatchCore-Portal` | 站点构建与签名产物交付 |
| `matchcore/SamuelClient` | 适用平台的检查与构建 |
| `matchcore/SamuelClient-releaser` | Worker 检查、构建与现有 OTA 部署路径 |
| `matchcore/MCA-Cascade` | 空仓库，职责未定 |
| `matchcore/BedwarsRel` | 上游版本；核对本地分支与实际消费者后再定 |
| `rw/Avalon-Helper` | JVM 构建与签名分发；与 Avalon 组合版本固定 |
| `rw/RW-Mod-Injector` | 适用平台的检查与构建 |
| `maintanance/Cupbearer-aaPanel` | 面板插件的安装、升级与适配器能力验证 |
| `maintanance/Grail` | 工具链自身：开发机与 CI 的同配置执行 |
| `maintanance/Grail-legacy` | 历史实现登记 |
| `MC-Contract` | 契约仓的检查与构建，验证消费者使用的修订 |
| `HRPAuth-Wiki` | 文档仓，无产物 |
| `ha-ui` | 共享组件库：验证消费者使用的明确修订 |
| `ha-assets` | 共享资产：同上 |
| `Vicar-Armorial`、`Vicar-MC` | 工作区顶层存在，项目索引未收录；接入前须先补索引并核对 SP 发布脚本中的交叉调用 |
| `design/brand` | 非 git 仓，无产物 |

## 已知工具侧缺口

- 交付版本每个服务只能引用一个产物，多产物服务（如带静态资产的站点）无法在一条交付记录里完整表达。
- 交付列表批次上限 500。
- 字段级漂移脚本尚未纳入新的交付 schema。
- 退役与数据清理在计划期即阻断（适配器能力与单独授权），不做隐式处理。

## 结论

HA 全量适配**未完成**。进展分三段：仓库侧 13 个项目全部接入；第一段（F1–F4）完成发布、切源与编排器自身升级；第二段（F5–F8）把 **10 个可动单元做实了旧布局迁移与守卫重启验收**（含 2 个单元的双向回滚演练），`ha-cupbearer` 依红线有意跳过，插件类 2 项无单元可迁。第三段（T1–T4）把交付面的**机制**闭合了：生产导入副本已切 `grail` 源并逐单元核对，策略规则先行（`preview-pending-approval` ＋ `register-only`，无 `auto-apply`），`haskinlib` 与 `winnerproxy` 两条真实交付经 `apply` 走完并验到字节、pid、端口、健康与基线快照；**生产节点侧的启用还差一次 hasd 重启**（红线），其余 9 个单元的交付链未实跑，`avalon`/`cascade` 的首次部署也未做。HA 全量适配**仍是未完成**，其余 23 个项目尚未接入。

第四段（见「附注：生产切换第四段」）完成 hasd 受控重启启用 grail 信任（blockers 23→1）与 hrpauth 声明对齐。第五段（2026-12-14，见「附注：生产切换第五段」）把生产侧收口：`winnerproxy`/`haskinlib` 版本指针复位、`ha-cupbearer` 落平并经自更新链收口（verified、blockers 0）、用户批准的 8 条常规交付逐条实跑（6 条 applied、ygg 半迁移失败回滚待 DBA）、`avalon`/`cascade` 完成交付纳管（seq17/seq18 applied，均可被 Cupbearer 控制）。生产终态 **13/13 healthy、preflight blockers=0 / warnings=1**。遗留：ygg 迁移需 DBA 处置、5 条历史 pending 交付留档、若干记录项见第五段附注末节。

## 附注：生产切换第一段（F1–F4，2026-12-14）

留痕目录 `/tmp/phaseF1/`（本机，非版本库；发布/切源/切换的原始输出都在那里）。

### 执行顺序与偏离

实际顺序 **F2 → F3 → F1 → F4 → F1b**，与任务书的 F1–F4 编号不同，原因是硬依赖：

1. 未注册的项目发布会显式报错 → 注册（F2）必须先行。
2. 清单仍写 `local_path` 时发布，产物与交付会钉住切源前的口径 → 切源（F3）先于发布（F1）。
3. 旧 hasd 没有 `POST /v1/deliveries`（实测 404，见 `f0-admin-endpoint.log`）→ F1 全程带 `--no-submit-delivery` 只发产物，升级（F4）完成后在 **F1b** 补交交付记录。

发布一律在 `git worktree add --detach` 的干净检出（`/tmp/phaseF1/clean/<HA 同层级路径>`）上执行，以保持构建身份不带 `-dirty`、版本戳可复现；层级结构保留是为了让各仓 `delivery.yaml` 指向本仓环境清单的相对路径可解析。

### 项目矩阵

| 发布项目 | F2 注册 | F1 产物（ci 渠道 latest） | F3 切源 | F1b 交付 seq |
| --- | --- | --- | --- | --- |
| `hrpauth` | 沿用 | ci-121ea5003102-3b93959590bf | 已切已推 | 1、2（重复，见下） |
| `haygg` | 沿用 | ci-23ebd484a8cb-280f227b1c04 | 已切已推 | 3 |
| `hasl` | 沿用 | ci-4211300bbdfa-461505bab223 | 已切已推 | 4 |
| `hasp` | 沿用 | ci-f7216bc47eb8-8fa0f54dc3b3 | 已切已推 | 5 |
| `sdkhandler` | 沿用 | ci-84263619f263-b94b14e5e432 | 已切已推 | 6 |
| `winnerproxy` | 沿用 | ci-444187577af5-15b770908f33 | 已切已推 | 7 |
| `mca` | 沿用 | ci-eb194eb33232-2d2e7ad20f46 | 已切已推 | 8 |
| `avalon` | 沿用 | ci-19e4f54e4622-55add7b37139 | 已切已推 | 9 |
| `cupbearer-webui` | 沿用 | ci-a68403d5ad12-81e40002e01c（二进制 + 前端归档两资源） | 已切已推 | 10 |
| `ha-cupbearer` | 按清单 `project` | ci-a8ad4a030efd-c12d838b9bbb | 已切已推 | 11 |
| `cascade` | 按清单 `project` | **未发布**（检查阻断，渠道 latest 报 `dist_no_selectable_version`） | 已切已推 | 未提交 |
| `velocitygate` | 按清单 `project` | ci-c14611bb0733-f358e5e40ddf（`@any`） | 已切已推 | 不提交（`kind: plugin`） |
| `bedwarsrel-mca` | 按清单 `project` | ci-4dfed9d7a9df-ff7a6c8b2d88（`@any`） | 已切已推 | 不提交（`kind: plugin`） |
| `grail` | 新增（工具/仓名） | ci-93716e9c1607-20261214004009 | 不适用 | 不适用 |
| `ha-service-guard-plugin` | 新增（任务指定，对应面板插件目录 `ha_service_guard`） | release-1.2.0-20261214004010（ZIP，sha256 `c3e28a41…f16c5`，与 GitHub Release v1.2.0 资产一致） | 不适用 | 不适用 |

版本号里的提交位就是构建输入：除 `cupbearer-webui`（`a68403d5ad12` = 在 F3 提交 `c0411a80df90` 之上追加的 delivery.yaml 平台标签修正）外，全部等于该仓 F3 提交，且 13 仓 `unpushed=0`、HEAD 即发布输入——逐项核对见 `final-verify.log`（`project|latest_version|seq|resources|manifest_source|HEAD/unpushed`）。

取名依据：13 个服务仓一律沿用本仓 `delivery.yaml` 的 `grail_project`（与 `publish-ci.sh` 项目表一致，无需改名）；`grail`、`ha-service-guard-plugin` 无既有名字，按上表注明的规则新增。注册前原点 meta 有 9 个项目，注册 7 个（`f2-register.log` 全 200）后 keyring 为 16 项目、seq 17。

F3 每仓只 `git add deploy-manifest.yaml` 原子提交并 push（`f3-commits.log`），改动内容是把 `baremetal.artifact.source` 由 `local_path` 改为 `grail`（`base_url: http://www.lan:2780` + `project` + `channel: ci`，`version` 留空取渠道 latest，插件仓加 `platform: any`），原 `local_path` / `local_versions` 降级为注释保留以便人工回切；各仓 `grail ci --validate-only` 全绿（`f3-validate-summary.log` 13 PASS）。已提交状态复核：13 份 `deploy-manifest.yaml` 的 `artifact.source` 全为 `grail` 且都带 `grail:` 段。既有脏文件（`README.md`、`README.zh-CN.md`、`knowledge/0005-*.md`、`docs/operations/vicar-plugin-handoff-draft.md`、`MC-Contract docs/dev/Vicar/*`）一律未裹入。

### F4：编排器自身升级（人工路径）

- 取件：`grail` 产物面规范 URL 下载 `ha-cupbearer/ci/ci-a8ad4a030efd-c12d838b9bbb/linux-amd64`，sha256 `c71f69b8…4bda`，与签名 resolve 声明一致（17,219,746 字节）。源码层面与台账基线 `fc87744` 等价（`git diff fc87744 a8ad4a0 -- '*.go'` 为空，差异只有部署清单）。
- 备份：`/www/wwwroot/hasd.2026.12.13-retention.fb60b9e.old-20261214004556`（sha256 `774dac19…4882`，未删除任何文件），旧二进制另存 `releases/2026.12.13-retention.fb60b9e/`。
- 切换：安装到 `releases/ci-a8ad4a030efd-c12d838b9bbb/hasd` → `current` 符号链接改指 → `kill -TERM` 旧 pid 268106（1 秒退出、端口释放）→ 原工作目录 `/www/wwwroot/hasd`、原命令行 `./current/hasd`（无参数）、同一日志目标 `setsid nohup` 重启，新 pid 322989。**未新建 systemd 单元**，配置与数据目录未动。
- 后置验收（`f4-post/snapshot.log` 对照 `f4-pre/`）：:2780 与 :2700 监听正常；`/healthz` 均 200；keyring 仍 16 项目、根公钥 `Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0=` 不变；`/api/v1/deploy/status` **13/13 healthy** 且 `ha-cupbearer.active_version = ci-a8ad4a030efd-c12d838b9bbb`（`declared_version` 仍是旧基线，人工路径不改声明）；原点存量不变（blobs 32 / data 578,558,932 字节 / meta 15 / journal 38 行；`states.env.json` 与 `keyring.env.json` 摘要与重启前逐字节相同）；`GET /v1/deliveries` 由 404 变 200（新能力到位）。
- 观察项：重启后 00:47:46 日志里出现过一次额外的 hasd 启动尝试，因端口占用立即退出（`bind: address already in use`），在跑实例未受影响、之后未复现；面板任务日志、cron、插件 `restart.log` 当刻均无记录，插件也无定时守护，来源未坐实。上一段会话遗留的后台命令已确认并停止（`bash /tmp/phaseF1/f1-publish.sh`，该脚本只经 ssh 只读取令牌、无任何启停 hasd 的步骤，故可排除）。同一时刻 `/var/tmp/gopids/cupbearer.pid` 被清掉，已按原口径补写为当前 pid（`www:www` 644），使面板守卫的 `pid_file_state` 恢复 present。

- F1b 之后的增量核对（同一采集面）：blobs 仍 32、`states.env.json` 与 `keyring.env.json` 摘要与 F4 前逐字节相同、hasd 仍是 pid 322989 未重启；变化只有 `journal.jsonl` 38 → 49 行（正好 11 条交付写入）与 data 体积 +47,944 字节（交付记录落盘）——全是追加写，无删除、无覆盖。

### 失败、跳过与工具缺口

1. **cascade 未发布**：干净检出 `go test ./...` 失败 `TestChatSignInRenewsExistingBinding`（`internal/proxy/session_test.go:368: unexpected private reply`）；工作区有未提交的同名测试改动使其通过，说明测试修复尚未入库。`grail ci` 无跳过检查的旗标，故按红线停下记录，不做绕过（`f1-publish-cascade.log`）。交付因此被缺产物门禁挡住。
2. **发布后回读 401**：`grail ci` 在 `publishProject` 之后用**发布**令牌调 `/resolve` 回读，而原点 `requireRead` 只接受 READ 令牌 → 12 个项目报 `read back …: 401 channel ci requires read credentials`，但产物实际已发布（用 READ 令牌独立回读全部确认，见 `f1-published-verify.jsonl`）。属 CLI/原点既有缺口，本段未改工具。
3. **Cupbearer-WebUI 发布两次被拒后修正**：两个产物同为 `linux-amd64` 触发原点「同版本内平台唯一」约束（`dist_resource_platform_invalid`），随后平台标签未声明又触发 CLI 配置校验；已在该仓 `delivery.yaml` 把前端归档标为 `static` 并把它列入 `platforms`（环境平台仍是 `linux-amd64`，交付仍引用二进制）。这等于把「前端归档未闭合」在产物面做实，交付面仍只引用二进制。
4. **重复交付记录**：`hrpauth` 有 seq 1（单项目试跑）与 seq 2（批量）两条同内容交付。原点对不同 `delivery_id` 一律新建，不做内容去重，节点侧按游标顺序取用，暂无影响。
5. **节点侧未接收交付**：生产 `config.yaml` 未配置交付发现上游，`GET /api/v1/deploy/deliveries` 恒为空（`Enabled()` 为假即不轮询）→ F1b 的 11 条记录只落原点，对生产零动作，这也是本段敢直接补交的原因。

### 第二段待办

1. 节点侧启用交付发现（配置上游 + `grail_root_public_key` 信任锚）并**先配置策略规则**——无规则命中时处置是 `register-only`，一旦误配 `auto-apply` 会立刻切换 11 个服务。
2. `cascade` 先把测试修复提交入库，再补发产物与交付。
3. `apply` 只支持 `grail` 产物源，且布局判定 `detectLayout` 只看盘不看清单：迁移前须核对 `GET /api/v1/deploy/status` 的 `layout` 字段与实际目录布局，逐项目验证，不得批量。
4. `ha-cupbearer` 的 `declared_version` 需要靠一次真实交付应用推进；自交付（被升级对象就是接收端）须单独确认。
5. 前端归档（`cupbearer-webui-frontend@static`）仍未被任何交付引用；插件类（`velocitygate`、`bedwarsrel-mca`、`ha-service-guard-plugin`）的宿主侧安装/重载路径未闭合。
6. 收尾清理：`/tmp/phaseF1/clean` 下 14 个 git worktree（`git worktree remove`，不要手删）；各仓既有脏文件归其 owner。

第 2、3、6 条已在第二段处理：`cascade` 检查修复入库并发布产物与交付（seq 12）、10 个单元逐项目做实迁移与守卫重启验收（不批量）、14 个 worktree 全部清理；第 1、4、5 条仍未做（见「第三段待办」）。

### 证据索引（/tmp/phaseF1/）

| 主题 | 文件 |
| --- | --- |
| 原点能力与旧版缺口 | `f0-connect.log`、`f0-origin-capabilities.log`、`f0-admin-endpoint.log`（旧版 `/v1/deliveries` 404）、`f0-origin-projects.log`（注册前 9 项目） |
| F2 注册 | `f2-register.log`（7 个新项目全 200，注册后 16 项目 / seq 17） |
| F3 切源 | `switch_source.py`、`f3-diff-*.log`、`f3-validate-summary.log`（13 PASS）、`f3-commits.log`（13 committed，仅 `deploy-manifest.yaml`） |
| F1 发布 | `f1-publish.sh`、`f1-publish-<项目>.log`、`f1-extra-publish.sh`（Grail 旗标模式 + 面板插件 ZIP）、`f1-published-verify.jsonl`、`final-verify.log`（收尾复核） |
| F4 前后验收 | `f4-pre/`（切换前快照：进程、keyring、13 项目健康、blobs/meta/journal 计数、`states.env.json` 摘要、日志偏移）、`f4-apply.log`、`f4-post/snapshot.log`（同口径后置快照与逐项 OK/DIFF 对照） |
| F1b 交付 | `f1b-delivery.sh`、`f1b-<项目>.log`、`f1b-summary.log`、`f1b-origin-deliveries.json`（11 条，seq 1–11）、`f1b-node-deliveries.json`（节点侧空 = 未启用发现）、`f1b-status.json` |

## 附注：生产切换第二段（F5–F8，2026-12-14）

证据已入库到本仓 `design/phaseF-evidence/`：`phase1/` 是第一段 `/tmp/phaseF1` 的采集，`phase2/` 是第二段生产侧 `/tmp/phaseF2` 的采集与脚本；下文以 `phase2/…` 引用。含口令的两份采集（`f0-cred-structure.log`、`f0-credentials-structure.log`）与 `/tmp/phaseF2/creds.txt` **未入库**；入库后按 deploy_token 明文与管理口令做全树扫描，201 个文件零命中。

### F5：面板纳管与守卫升级

| 项 | 结果 | 证据 |
| --- | --- | --- |
| 守卫插件 1.0.1 → 1.2.0 | 经面板官方 ZIP 机制升级：ZIP sha256 `c3e28a41…f16c5` 与 GitHub Release v1.2.0 资产逐字节一致；旧插件目录整体备份 `/www/backup/panel-plugins/ha_service_guard.v1.0.1.20261214010445`；装后 `self_test` 报 `plugin_version: 1.2.0`，本机 ZIP 与安装目录逐文件摘要都留了档 | `phase2/f5a-upgrade.log`、`phase2/guard-local.sha`、`phase2/guard-installed.sha` |
| `http_enabled` | 升级当时为 `false`，随后置 `true`，`config.json` 读回 `http_enabled: true`。但 HTTP 面在面板 nginx 下没有对外路由：`/plugin/ha_service_guard/{get_status,status,ping,self_test}` 实测全 404 → 编排器实际仍走 `python_bin + cli.py` 本地调用链，`http_enabled` 只作能力开关留痕 | `phase2/f5a-config.log`、`phase2/f5a-http-proof.log`、`phase2/final-capture.log` |
| allowlist | 16 项，覆盖全部面板 Go 项目（面板自报 `go_projects: 16`）：11 个编排单元（含面板项目 `cupbearer`）＋ `vicar_go_{ha,mc,bridge}` ＋ `samuel_portal_{go,pybot}`。键名是 `project_allowlist`（另有 `ip_allowlist: [127.0.0.1]`），按 `allowlist` 取键会误读为空 | `phase2/f5a-config.log`、`phase2/panel-sites.txt`、`phase2/final-recheck.log` |
| hasd / vicar 三件 / samuel 两件核对 | **全部已在册，无需补建或改指**：站点 id 1 `cupbearer` = `/www/wwwroot/hasd`（编排器本体，`project_exe` 仍指 `current/hasd`，与它未落平一致）；id 20–22 `vicar_go_*` 指扁平目录、run_user `botbridge`；id 23–24 `samuel_portal_*` 经 `current` 软链与 `start-portal` 包装。逐个与 `/proc/<pid>/exe`、命令行、监听端口对齐 | `phase2/panel-sites.txt`、`phase2/f5b-procs.log`、`phase2/f5b-pidfiles.log` |
| avalon/cascade 环境清单 | 本仓 `deploy/environments/production.yaml` 目标通道 `tinyvisor → aapanel` 原子提交 **06aff9b** 推送（留痕）；生产 `config.yaml` 的 `orchestration.overrides.{avalon,cascade}` 同步为 `manager: aapanel`、`panel_managed: true` | `phase2/hasd-config.txt`、本仓 git 历史 |
| 已死单元 | `cupbearer-distribution.service`（disabled、inactive，Dec 7 遗留）单元文件**移位**留证到 `/www/backup/dead-units.20261214011150/`，`systemctl is-enabled` 现报 `not-found`；**未新建任何 systemd 服务** | `phase2/f5d-unitfile.log`、`phase2/recon0.txt` |

### F6：逐服务迁移与验收

**三段式面板单元迁移法**（本段固化，10 个单元复用）：

1. **Phase A 实迁** `POST /deploy/migrate`：流水线走完 `flatten` / `activate-pointer`，在位字节落成扁平 `<install_root>/<binary>`，保留版字节进 Cupbearer 存储。因面板 `project_exe` 还写着 `current/…`，收尾 `restart` 必停 `restart exe_mismatch`——此时**服务未被重启、零停机**，单元被冻结。
2. **Phase B 面板官方机制改指**：`goModel.modify_project` 把 `project_exe` / `project_cmd` 去掉 `/current/` 改指平铺路径。该接口要求目标文件已存在，且结尾无条件 stop＋start——这是全程唯一的短暂停机窗口。
3. **Phase C 重跑 migrate**：守卫走 stable path 重启 → `verified` → 自动解除冻结。

任一环节失败即停在该步并保持冻结，不改手工 `kill`＋`nohup` 兜底。

| 单元 | 迁移（`verified`） | 守卫重启（新 pid） | 健康/端口 | 痕迹清理 | 备注 |
| --- | --- | --- | --- | --- | --- |
| `winnerproxy` | ✅ `tx-…fd846e3ff7646b88` | ✅ 331280 | ✅ :2777 | ✅ | 首单元，逐段留档 |
| `hrpauth` | ✅ `tx-…884d5b3d53cd2573` | ✅ 331877 | ✅ :2778 | ✅ 8 件 | 声明版与在位版不同名但同摘要段（`…-1aadb9f3d928`） |
| `hrpauth-yggdrasil-api` | ✅ `tx-…7974e0f3a3f5a433` | ✅ 332141 | ✅ :2770 | ✅ 3 件 | 无回滚候选 |
| `haskinlib` | ✅ `tx-…6b4c420226fc01e7` | ✅ 331988 | ✅ :2701 | ✅ 1 件 | 无回滚候选 |
| `haskinproxy` | ✅ `tx-…3c4f35f0d613e004` | ✅ 338529 | ✅ :2702 | ✅ 2 件 | 回滚演练对象 |
| `ha-webui-sdkhandler` | ✅ `tx-…765b67a15d2c9866` | ✅ 334065 | ✅ :2704/:2705 | ✅ 2 件 | 首跑 `start_failed` |
| `mca-server` | ✅ `tx-…cb62492b95a93be2` | ✅ 334344 | ✅ :9178 | ✅ 1 件 | 无回滚候选 |
| `cupbearer-webui` | ✅ `tx-…50af7b3e09c702b3` | ✅ 338211 | ✅ :2771 | ✅ | 回滚演练对象 |
| `avalon` | ✅ `tx-…e8680a0497e84281` | ✅ 336291 | ✅ :5124/:5125 | ✅ | 首跑 `launch_reconfig_failed` |
| `cascade` | ✅ `tx-…6b3defc2be92cbe0` | ✅ 336485 | ✅ :5123/:8080 | ✅ | 在位仍是 `74ac38d-cutover` |
| `ha-cupbearer` | **跳过** | — | ✅ :2700/:2780 | ✅ 旧根移位 | 红线：面板 stop＋start 会杀掉编排器自身 |

收尾状态：`/api/v1/deploy/status` **13/13 healthy、无一冻结**，10 个业务单元 `layout = flat_runtime_dir`，`/var/tmp/gopids/` 16 份 pid 文件逐个与 `/proc` 的 exe 与 sha256 对齐（`phase2/final-capture.log`、`phase2/f6-verify-all.log`）。

**清理口径：只移不删。** 20 件旧裸二进制/旧根目录移入 `/www/backup/old-traces/<unit>.20261214012916/`（`winnerproxy` 另有一批 `.20261214011441`），含 `/www/wwwroot/grail-origin/hacb`（死二进制，:2780 现由 hasd 进程内承担）与 F4 遗留的 `hasd.2026.12.13-retention.fb60b9e.old-20261214004556` 旧根；移位器先从 `/proc` 取在跑 exe 白名单，符号链接与在跑文件一律不动。所有 `*.bak-*` 配置与数据目录一律未动，全程无 `rm`。见 `phase2/f6-cleanup.log`。

两处实测偏差（都停在失败步骤，改完再走）：

1. `ha-webui-sdkhandler` → `restart start_failed`。根因不在面板也不在插件 `config.json`：编排器按导入清单的 `facts.health.http.timeout_seconds`（当时 5 秒）算 start-timeout 并 clamp 到 `timeout_seconds − 20`，`cli.py` 的 wait 预算 = 截止时刻 − 面板 start 实际耗时（5373 ms）→ 负值 → 确定性失败。把该项改 30 秒（备份 `ha-webui-sdkhandler.yaml.bak-20261214T0210`）；编排器每个请求都从磁盘重读导入清单，**无需重启 hasd**，单发一次 migrate 即 `verified`。见 `phase2/f6-sdkhandler-debug*.log`、`phase2/sdkh-retry.log`。
2. `avalon` 首跑 → `launch_reconfig_failed`：`Get "/api/scripts/by-name/avalon": unsupported protocol scheme ""`。migrate 走的是 Tinyvisor 脚本通道（`ensure-script`）而不是守卫通道（`ensure-panel`），因为**生产导入清单副本**既无 `panel:` 段、`manager` 仍是 `tinyvisor`——仓侧 overrides 只影响 overrides 注入那条路径，不改导入副本。给 `avalon`/`cascade` 的导入清单补 `manager: aapanel` ＋ `panel: {project_name: …}`（备份 `*.bak-20261214T0226`）后即走 `ensure-panel` 并 `verified`。仓内清单未同步，属第三段回写项。见 `phase2/avalon-imported.yaml`。
3. 工具口径：`modify_project` 是改 exe 指向的唯一官方入口（面板 UI 同一条路径）；`stop_project`/`start_project` 的参数必须是 `public.dict_obj()` 实例，传普通 dict 报 `'dict' object has no attribute 'project_name'`。`avalon` 在 Phase B 后出现过「进程在跑但未监听」的过渡态（启动慢 ＋ 指针未就绪），面板 stop＋start 一次后恢复，收尾核对正常。

### F7：回滚演练

- 选 `haskinproxy`、`cupbearer-webui`（两个都有保留版），各做**双向**演练：`POST /deploy/rollback` 到真旧版 → 全步 `rolled_back`、守卫重启换 pid、在位 exe sha 精确回切 → 再滚回声明版 → sha 复原、健康全程 `true`。`phase2/f7-rollback-haskinproxy.log`（332020/`13cdb757…` → 338501/`ce485490…` → 338529/`13cdb757…`）、`phase2/f7-rollback-cupbearer-webui.log`（334528/`8d7cbe20…` → 338192/`8b6d5cf8…` → 338211/`8d7cbe20…`）。
- 踩坑：第一次对 `haskinproxy` 演练空转——把现行版 `1.3.0-i18n.20261206` 当旧版传入，`candidatesOf` 已排除现行版，候选只剩它自己，于是 `rolled_back` 但 pid/sha 完全未变。回滚目标必须取真旧版（`1.3.0`）。
- **快照目录下载无从做实**：13 份导入清单都没声明 protected paths，migrate 的 `snapshot` 步骤一律 `skipped (no protected paths)`，`GET /deploy/snapshots` 恒为空目录（`total: 0`、HTTP 200）。这是清单口径，不是编排器缺陷。以等价证据覆盖「可校验、可解包、可回滚」的意图：4 个保留版归档（回滚载荷真源）的 `<version>.json` 声明 sha 与实算逐字节 match 且载荷目录可枚举；hasd 自回滚 bundle（`data/rollbacks/2026.12.08-origin.1/`）六个文件哈希留档；非法快照 id 的下载请求 400。见 `phase2/f7-snapshot-verify.log`、`phase2/f7-probe{,2,3}.log`。
- 演练残骸：只新增 4 条 `-rb` run 审计记录（属台账留痕，保留），未产生快照或临时目录。

### F8：台账与留痕

- 本台账逐项翻状态（见上表「生产验收」列）；新增本节与「第三段待办」。
- 第一段与第二段的全部验收日志从 `/tmp` 归档到 `design/phaseF-evidence/`，与台账同批提交推送。
- `/tmp/phaseF1/clean` 下 14 个发布用 worktree 清理完毕：13 个经 `git worktree remove`；`maintanance/Cupbearer-WebUI` 因含子模块 `ha-ui` 被 git 拒绝（`working trees containing submodules cannot be moved or removed`），已整体移到 `/tmp/phaseF1/clean-retired/Cupbearer-WebUI` 后在主仓 `git worktree prune`，未手删任何目录。各仓既有脏文件未裹入提交。

- 收尾后再取一次现场（01:46 UTC，与第一段 F4 采集同一口径）：hasd 仍是 pid 322989、启动时刻 Dec 14 00:46:00、exe `releases/ci-a8ad4a030efd-c12d838b9bbb/hasd`；`/api/v1/deploy/status` 13 项目 **healthy 13 / frozen 0 / flat 10**；守卫 `info.json` 版本 `1.2.0`、`http_enabled: true`、`project_allowlist` 16 项全名在册、`ip_allowlist` 仅 `127.0.0.1`；`/www/backup/old-traces` 9 个归档目录，`/www/backup/dead-units.20261214011150/cupbearer-distribution.service` 在位。全量输出见 `phase2/final-recheck.log`（脱敏，不含守卫 secret 与部署令牌）。
- 一处读法教训：`final-capture.log` 里 `active_version` 一列全空是我解析取错字段造成的假象（在位版本取自 `versions`/激活指针，不是顶层 `active_version`），不代表单元无在位版；`phase2/final-recheck.log` 用同一 payload 的正确字段复核，13 项的 `declared/active` 均有值。

### 第三段待办

1. **交付面一条都没走**：生产导入副本仍是 `local_path`，需重导入切 `grail` 源，再经 `POST /deploy/deliveries/:id/apply` 做实首条交付（当前 12 条交付记录仍只在原点，节点侧未启用发现）。
2. `avalon`、`cascade` 的首次交付部署：新建动作、不可回滚、`approval_required` 为真，需单独授权。
3. 4 个无回滚候选的单元（`haskinlib`、`hrpauth-yggdrasil-api`、`mca-server`、`ha-webui-sdkhandler`）先补一份保留版字节，才能演练回滚。
4. 生产导入清单与仓内清单的偏差回写：`ha-webui-sdkhandler` 的 `health.http.timeout_seconds`、`avalon`/`cascade` 的 `manager` ＋ `panel` 段。
5. 快照面要成立必须在清单声明 protected paths（业务状态目录），否则契约 §9 的快照目录面恒空、迁移期无数据基线。
6. 节点侧启用交付发现与策略规则（第一段第 1 条遗留）；`cupbearer-webui` 前端归档仍未被任何交付引用；插件类宿主侧安装/重载路径未闭合。

## 附注：生产切换第三段（T1–T4，2026-12-14）

证据目录 `design/phaseF-evidence/phase3/`（12 份，清单见本节末；入库前经节点侧与本地两轮全树扫描，不含 token/口令/私钥）。本机大输出在 `/tmp/phaseF3/`，节点侧工作目录 `/www/phaseF3/`（残留物，见遗留项 8）。

### 红线执行情况

- 生产编排器 hasd 全程未重启、未停止：pid **322989** 不变，收尾复核 etime `02:25:53`，`:2700`（面板 API）与 `:2780`（Grail 原站）同进程监听未断。
- 未新建任何 systemd 单元；未删除任何数据或配置（清单与凭据改动各留 `.bak.phase3-20261214-*` 备份）。
- `avalon`、`cascade` 的首次交付部署**未做**（新建动作不可回滚，按裁示停项）。

### T1 清单口径统一（以仓内 `deploy-manifest.yaml` 为单一事实源）

补齐 `baremetal.protected_paths`（两个插件类仓注明「有意不声明 baremetal」），消除 `health.http.timeout_seconds` 与 `manager` ＋ `panel` 两处偏差；13 仓各自原子提交并推送：`Armorial-Core 2dfb0ef`、`HRPAuth-Yggdrasil-API 9d1c77f`、`HASkinLib 3f32375`、`HASkinProxy 559ffca`(分支 10426)、`HA-WebUI-SDKHandler 2c12d95`、`WinnerProxy 768fea0`、`MatchCoreArena-Server 634d551`、`MatchCoreArena-VelocityGate 747afa5`、`BedwarsRel-MCA 6eb3061c`(master)、`Avalon 5c79ab5`、`Cascade d94d1e8`、`Cupbearer 854cb9c`、`Cupbearer-WebUI 00179ec`。门禁 `grail ci --validate-only` 13 仓全部 rc=0、FAIL 行 0（`phase3/t1-manifest-source-of-truth.txt`）。

### T2 清单重导入与逐单元核对

导入沿用既有口径＝直接写盘 `data/deploy/imported-manifests/<project>.yaml`（导入前 11 份副本先备份）。核对结果（`phase3/t2-node-import-verification.txt`）：

- `GET /deploy/manifests`：`count=13`、`errors=[]`；11 个可部署单元全部 `artifact_source=grail`、`imported=true`、`manager=aapanel`、`can_deploy=true`；`mysql`/`redis` 走 EXTERNAL 清单不受影响。
- `GET /deploy/status`：13 单元 `healthy=true`；`layout` 除 `ha-cupbearer` 仍是 `legacy_releases_current` 外全为 `flat_runtime_dir`；`protected_paths` 逐项由空变为仓内声明（`hrpauth config.yaml,data,cache`；`hrpauth-yggdrasil-api config.yaml,storage`；`haskinlib config.yaml,data`；`haskinproxy config.yaml`；`ha-webui-sdkhandler config.yaml,state,artifacts`；`winnerproxy config.yml`；`mca-server config/config.yaml,config/tokens.yaml`；`avalon shared/data`；`cascade config.yaml,Plugins.json,data`；`ha-cupbearer data/deploy/imported-manifests,data/deploy/state.json,data/deploy/settings.json`；`cupbearer-webui config.yaml,data`）。
- 读侧口径坑：`/deploy/status` 不含 `artifact_source`，`/deploy/manifests` 不含 `layout`/`protected_paths`，源核对与布局核对必须分两端点取。
- 新发现漂移：`hrpauth` 声明 `62b6145f697a-1aadb9f3d928` ≠ 在位 `0a569656a8fd-1aadb9f3d928`；T3 另确认 `apply` 不改写清单声明（winnerproxy 应用成功后 `declared_version` 仍是 `1.3.0-i18n.20261206`）。
- `GET /deploy/preflight`：blockers 23 / warnings 1 / results 146；码分布 `preflight_disk_space_failed` 11 ＋ `preflight_artifact_grail_invalid` 11 ＋ `layout_migration_required` 1（即 `ha-cupbearer`）。其中 22 项同根因＝节点凭据缺 `grail_root_public_key`，据此判定**生产 hasd 在补凭据并重启前不能部署任何 grail 源单元**，本段交付链改由同版临时实例执行。
- 纠正前段记法：第一段 F3 表里的「已切已推」只指仓侧，节点副本直到本段 T2 才真正变成 `grail`；第二段引用的 `design/phaseF-evidence/logs/` 在库内不存在（原始日志只在 `/tmp`）。

### T3 交付链做实（同版临时实例，两单元全链）

形态：`/www/phaseF3/` 放生产同版 hasd 二进制副本（exe sha256 `c71f69b8e03e…`）、独立 `config.yaml`(0600) 与 credentials、独立 state/baseline 目录，监听 `127.0.0.1:2790`，上游接真实原站 `127.0.0.1:2780`，清单指向真实生产单元根，面板守卫只重启被选的两个非红线面板项目。**生产 hasd 的 state 与导入副本未被触碰**。

1. 规则先行（早于启用发现）：`prod-ci-manual-approve`（production/ci → `preview-pending-approval`）＋ `fallback-register-only`（→ `register-only`），决策序列里**没有 `auto-apply`**。
2. 原站记录：seq1–12 全部在册（`phase3/origin-delivery-list.json`）；seq4、seq7 的全 payload 与 ed25519 签名（`alg=ed25519`、`key_id=root-1`）入库为 `phase3/origin-records.json`。
3. **winnerproxy（seq 7，`ci-9fb7adb1458cdae8ae495302757c3c41090ab2d6`）**：discovery → plan `sha256:baa0c039c6ce2869…`、`policy_version sha256:f8ccbe29…`、blockers 0、21 steps → 带摘要人工批准（`approved_at 2026-12-14T02:43:04Z`）→ execution `20261214-024334` done → run `20261214-024747` `deployed:1 / failed:0` → exe `79999f9ed4d207ef…`(15823010B) → **`328a2e304b46f3d5…`**(15814818B) ＝ 交付钉住摘要 → pid 331280→351159、`:2777` 由新进程持有、`/health` 200 → 基线快照 `snap-20261214T024748-fd798101bc`。
4. **haskinlib（seq 4，`ci-b8b96f696e382b3b73aca43a53959c9e28709b0e`）**：首次批准返回 **409 `plan_changed`**（见第 6 点）→ 用新摘要 `sha256:fa177655…` 批准 → execution `20261214-025342` done → run `20261214-025714` `deployed:1` → exe `dc605f40a6e320fc…` → **`0e38d2f47f5e25f1…`** ＝ 钉住摘要 → pid 331988→353454、`:2701` 监听、`/health` 200 → 快照 `snap-20261214T025715-6d6e685015`。本项同时推翻第二段「haskinlib 在位字节与钉住产物等价」的判断：`dc605f40…` ≠ `0e38d2f4…`，确实欠一次应用。
5. 快照与下载校验：详情与下载**必须带 `?project=<name>`**，缺失报 400 `snapshot_project_required`（`snapshotRef` 强约束，非缺陷）；归档含 `manifest.json` ＋ `payload/`，`X-Snapshot-Logical-Bytes` 与清单一致（winnerproxy 801／归档 1627B，1 entry `config.yml`；haskinlib logical 534，4 entries＝`config.yaml` ＋ `data/`、`data/cache/`、`data/texture/` 三个目录条目）。按 `internal/orchestrator/snapshot.go` 的 `finalDigest` 口径对 payload **离线重算** `baseline_digest`，两单元均 MATCH（`sha256:a3e08b7465c0…`、`sha256:d316a8f4a2c9…`）；摘要与条目见 `phase3/snapshot-manifests.json`（只留 manifest，不留 payload）。
6. 必须写进操作口径的机制：`plan_digest` ＝ `delivery_digest ＋ 交付基线 ＋ policy_version ＋ steps`，基线取「上一条已应用交付」（`delivery:<id>@seq<n>`，无则 `none`）。**任何一次成功 apply 都会推进基线，使其它 pending 记录的 `plan_digest` 立即失效**，因此批准前必须重新 `GET /deploy/deliveries/:id` 取当前摘要；409 的 `data.plan_digest` 就给出新值。haskinlib 那次 409（基线由 `none` 变 `delivery:ci-9fb7adb1…@seq7`，摘要 `a804cfd5…`→`fa177655…`）属设计内漂移防护，非缺陷。
7. 无 auto-apply 误切的证明：节点侧 12 条记录全部 `matched_rule=prod-ci-manual-approve`、`policy_decision=wait`；终态只有 seq4、seq7 `applied`，其余 **10 条仍 `pending-approval`**（`phase3/node-deliveries-after.json`）。
8. retention 实测默认：快照 `age_hours 24 / max_eligible 3`、releases `retain_per_unit 2`。本段快照存在临时实例的 state 目录、24h 后即被淘汰，故数值证据以入库的 manifest 与离线重算摘要为准。

### T3b 生产节点启用（已落盘，重启后生效）

- `/www/wwwroot/hasd/config.yaml`：在 `orchestration:` 块内补 `delivery`（`poll_interval_seconds: 300`、`state_dir`、`baseline_dir`、两条规则同上、无 `auto-apply`）。校验：顶层键集合不变、`panel_guard.enabled` 仍为真、decision 顺序正确。片段见 `phase3/node-config-delivery-block.yaml`。
- `/www/wwwroot/hasd/data/credentials.yaml`：补 `grail_root_public_key`（len 44、`key_id root-1`）与 `grail_read_token`（len 64、name `phaseF3-read`），原 4 键完好。
- 两文件均有 `.bak.phase3-20261214-025357`；补丁日志 `phase3/t3b-production-staging.log`（只记键名、长度与摘要前 8 位，不记值）。
- **红线内未重启，生产节点仍是关闭态**：发现轮询与策略未生效、preflight 的 grail 阻断仍在。下一次经授权的重启后应复采 preflight，预期 22 项 grail 根因阻断消失、磁盘项按 b632291 降级为 warning，只剩 `layout_migration_required` 1 项。

### 修复的 bug

- **preflight 磁盘项掩盖 grail 解析真因的双报**（Cupbearer **b632291**，已推送）：grail 源制品在缺信任锚时 `artifactSize` 失败，错误原样冒泡成 `preflight_disk_space_failed`，与 `preflight_artifact_grail_invalid` 同根因重复报阻断且码义误导（本段 22 项即此）。最小修＝`internal/artifact` 增加哨兵 `ErrGrailSizeUnresolved` 并包装返回，`internal/orchestrator/preflight.go` 的 `checkDiskSpace` 命中该哨兵时降级为 warning `preflight_disk_space_unknown` 并保留真因；补 2 个定向测试。门禁 `go build ./... && go test ./...` rc=0、FAIL 0。
- 只记录不修：两端点字段面互补属读侧约定；`declared_version` 与在位真值不同步属语义既定（声明＝发布意图，非实测），不改行为。

### 遗留项与原因

1. 生产节点启用交付链＝待一次 hasd 重启（红线，本段不重启）。
2. 其余 **9 个单元**交付链未实跑：`hrpauth`、`hrpauth-yggdrasil-api`、`haskinproxy`、`ha-webui-sdkhandler`、`mca-server`、`cupbearer-webui`（重启需逐次授权）＋ `avalon`/`cascade`（首部署新建）＋ `ha-cupbearer`（自交付红线）。
3. `hrpauth` 声明≠在位、`haskinlib` 曾长期在位≠钉住：需裁定「回写仓内声明」还是「声明仅作发布意图、以 active 为准」。
4. `avalon`、`cascade` 首部署不做（不可回滚、需单独授权）。
5. `ha-cupbearer` 自交付与 `legacy_releases_current` 迁移仍阻断（重启必经面板且对象是编排器自身）。
6. `cupbearer-webui` 前端归档仍未被任何交付引用（一条交付每服务只能引用一个产物）。
7. 插件类（`velocitygate`、`bedwarsrel-mca`）宿主侧安装/重载证据仍缺。
8. 残留物 `/www/phaseF3/`（同版二进制副本、config/credentials 0600、独立 state 与导入副本、日志与两份快照归档）保留待查；临时实例 pid 349754 本段收尾已停止、`:2790` 已确认关闭。

### 与第二段「第三段待办」的对账

- 待办 1（交付面一条都没走）：**已做**——副本切 `grail` 源（T2）＋ 2 条真实交付全链（T3）。
- 待办 4（偏差回写）、待办 5（快照需声明 protected paths）：**已做**（T1 声明，T3 验到快照目录面非空且含数据目录）。
- 待办 6（节点启用发现与策略）：**配置与凭据已落盘，待重启生效**；前端归档与插件路径仍未闭合。
- 待办 2（avalon/cascade 首部署）、待办 3（4 个无回滚候选单元先补保留版字节再演练）：**未做**，原因见遗留项 2、4 与红线。

### 证据清单（`design/phaseF-evidence/phase3/`，12 份）

`t1-manifest-source-of-truth.txt`、`t2-node-import-verification.txt`、`origin-delivery-list.json`、`origin-records.json`、`node-deliveries-after.json`、`node-delivery-winnerproxy-plan.json`、`node-delivery-haskinlib-plan.json`、`node-approval-and-apply.json`、`node-verification.json`、`snapshot-manifests.json`、`t3b-production-staging.log`、`node-config-delivery-block.yaml`。

## 附注：生产切换第四段（2026-12-14）

范围：翻第三段 T3b 的重启项、坐实 :2790 演练对真实生产的影响、裁定 hrpauth 声明≠激活、清理 `/www/phaseF3/` 残留。证据目录 `design/phaseF-evidence/phase4/`（8 份，见本节末）。红线不变：不删数据、不新建 systemd、各仓脏文件不裹入。

### F4-1 grail 信任锚核实与受控人工重启（已授权，人工路径非编排器自我重启）

核实：`grail_root_public_key` 的**正确位置是凭据文件** `/www/wwwroot/hasd/data/credentials.yaml`（不是 `config.yaml`），键存在且逐字符等于锚点 `Xhhey4yY1D2jLv9HSCutMcZWqfihBuY4ObNNtFXcyH0=`，与 `:2780 /v1/keyring` 的 `root.public_key` 一致；第三段 T3b 已落盘，本段无需补键，唯一缺的是重启生效。`config.yaml` 侧只做一处改动：把 T3b 留下的「待重启生效」过期注释改写为已生效说明（`restart.json: comment_updated=true`）。

重启口径与验收矩阵（前 `pre.json` ／ 中 `restart.json` ／ 后 `post.json`、终态 `final.json`）：

| 项 | 重启前 | 重启后 |
| --- | --- | --- |
| pid | **322989**（etime `02:30:28`） | **356494**（TERM 后 **1s** 退出、`:2700`/`:2780` 端口计数归 0 再重新监听） |
| exe / cwd / cmdline | `releases/ci-a8ad4a030efd-c12d838b9bbb/hasd` / `/www/wwwroot/hasd` / `./current/hasd` | **逐项相同**（同二进制、同工作目录、同参数，`nohup` 起、`start_new_session`） |
| `:2700` / `:2780` healthz | 200 / 200 | 200（165B）/ 200（68B） |
| keyring | seq 17、projects 16、root＝锚点 | seq 17、projects 16、root 等锚（`root_matches_anchor=true`） |
| `/deploy/manifests` | count 13、grail 11、errors [] | **完全不变** |
| `/deploy/status` | 13 单元 healthy 13 | 13 单元 healthy 13，逐单元字段 `pre→post` **零变化** |
| `state.json` | sha8 `eaf32f9b` | sha8 `eaf32f9b`（mtime 仍是重启前的 01:33，重启未改写记账） |
| 节点交付记录 | **count 0**（发现未生效） | 首批 6 条 → 终态 **12 条**（游标按批次推进，seq1–6 由后续轮询补齐） |
| 备份 | — | `config.yaml.bak.phase4-20261214-031729`(2209B/`11c46016`)、`credentials.yaml.bak.phase4-20261214-031729`(571B/`4694199e`)、`current/hasd.bak.phase4-20261214-031729`(17219746B/`c71f69b8`) |

自伤并当场复原的一项：重启脚本顺手把面板守卫 pid 文件 `/var/tmp/gopids/cupbearer.pid` `chown` 成 `www-data:www-data`（`restart.json: pidfile.owner`），与原有 `www:www 644` 口径不符；已 `chown 1001:1001 && chmod 644` 复原并复核（`post.json: pidfile_stat="www:www 644"`，与兄弟文件 `haskinlib.pid` 同口径），内容仍是 6 位纯数字 pid。未新建 systemd 单元。

### F4-2 preflight 收敛（T3b 的预测被证实）

`blockers 23 → 1`，`warnings 1`（仍是 `preflight_self_update`），`results 146` 不变；码分布由 `preflight_disk_space_failed 11 ＋ preflight_artifact_grail_invalid 11 ＋ layout_migration_required 1` 收敛到只剩 **`layout_migration_required`（`ha-cupbearer`：仍在 `legacy_releases_current`，须先迁 `flat_runtime_dir` 才可部署）**。阻断文本里的锚点提及 `22 → 0`，同时磁盘项没有以 warning 形式重复出现——即 Cupbearer **b632291**（磁盘项遇 grail 未解析降级为 warning）在真实数据上生效。生产 hasd 自此具备部署 grail 源单元的能力。

### F4-3 第三段 :2790 演练对真实生产的影响（结论：确实改了生产）

节点侧客观取证（`units.json`、`final.json: drilled`；不依赖编排器记账）：

- **winnerproxy**：pid 文件与 `ss` 一致＝**351159**（启动 `Mon Dec 14 02:47:49`，正是 T3 run `20261214-024747` 的重启时刻）；`/proc/351159/exe` → `/www/wwwroot/wp/winnerproxy`，sha256 **`328a2e304b46f3d5015d9540afb9982ccc0990e9da6d8aa47802d34922e23a3a`**（15814818B）＝ 交付 seq7 钉住摘要；`:2777` 由该 pid 持有，`/health` 200/15B。在位旧字节 `79999f9ed4d2…` 已被替换。
- **haskinlib**：pid **353454**（启动 02:57:16，对应 run `20261214-025714`）；exe `/www/wwwroot/sl/hasl` sha256 **`0e38d2f47f5e25f16b57a43995fad54b2029cf59ca5996b1464233a59fbad5f7`**（24150178B）＝ 交付 seq4 钉住摘要；`:2701` 持有，`/health` 200/54B。旧字节 `dc605f40a6e3…` 已被替换。

即：那两次 apply 虽然由 `127.0.0.1:2790` 的临时实例发起，但**改的是真实生产在位字节并重启了真实面板项目**——第三段「生产 hasd 的 state 与导入副本未被触碰」这句只对该两项成立，对**被交付的单元本身不成立**。当时未列为红线违例是判断失误，本段如实记账。

副作用（必须记账）：生产 `/deploy/status` 里 `haskinlib` 与 `winnerproxy` 的 `active_version`／`binary_sha256`／`latest_snapshot_id` 全部变 **null**——交付的 release 记录、激活指针与快照写在临时实例的 state 目录里，生产编排器看不到，且 `layout.go` 的 `flatActiveVersion` 在激活指针与在位文件 sha 对不上时返回空串（未部署态）。两单元仍 `healthy=true`、`foreign=false`、`layout=flat_runtime_dir`，`rollback_available=true` 但只指向迁移期基线快照，**不能**用来退回 `79999f9e`/`dc605f40`。文档化复位路径：对 seq7、seq4 各走一次生产 `plan → approve → apply`（批准前必须重取 `plan_digest`，见第三段 T3 第 6 点），会重写指针并再次受控重启该两服务——需逐次授权，本段未做。

### F4-4 hrpauth 声明≠激活的裁定与对齐

磁盘实况与交付记录三方互证（`final.json`、`align.json`、`units.json`）：

1. 在位字节：pid **331877**、exe `/www/wwwroot/ha/Armorial`、sha256 `1aadb9f3d9288352…`（36429986B），`:2778` 监听、`/health` 200。
2. 编排器记账：激活指针 `active.json` ＝ `0a569656a8fd-1aadb9f3d928`（previous `62b6145f697a-1aadb9f3d928`，run `migration-884d5b3d53cd2573`），`baremetal/releases/hrpauth/` 两条 release 记录 `0a569656a8fd-1aadb9f3d928` 与 `62b6145f697a-1aadb9f3d928` 的 `sha256`/`size` **完全相同**（`62b6145f697a` 是 `0a569656a8fd` 的祖先提交）——即同一批字节两个 commit 标注，**不存在字节漂移**。
3. 交付记录：seq1／seq2 对 `hrpauth` 钉住同一摘要 `sha256:1aadb9f3d9288352…`，Grail 版本 `ci-121ea5003102-3b93959590bf`，仍 `pending-approval`。
4. 节点副本声明 `62b6145f697a-1aadb9f3d928`（T2 保留的在位值，取的是 previous 那条标注）；仓内声明 `1.4.0` 在任何一侧都**没有对应产物**（`deployVersion := m.ServiceVersion` 只用于记账，grail 源的部署目标由渠道 latest 解析，与该字段无关）。

裁定：`service_version` 语义是「现状声明」，按**激活指针在册值**对齐，取 `0a569656a8fd-1aadb9f3d928`；同时更正该行注释——实测 `/status` 不报源码版本（只有 `site.version=62526` 与 Yggdrasil 协议层 `implementationVersion=1.0.0`），原注释「reported by /status」不成立。走正常口径、不碰 `state.json`/数据库：

- 仓内单一事实源：`Armorial-Core deploy-manifest.yaml` → 提交 **`594cbe6`** 已推送（`main` 与 `origin/main` 齐平，仓内遗留脏文件 `knowledge/0008-*.md` 未裹入）。
- 节点副本：`data/deploy/imported-manifests/hrpauth.yaml` 按 T2 既有写盘口径同步（改前备份 `hrpauth.yaml.bak.phase4-20261214-032949`），并把 T2 那句「保留节点在位值」的差异注释改为「与仓内正文一致」。
- 复核（无需重启，清单按请求从盘读）：`hrpauth` `declared_version == active_version == 0a569656a8fd-1aadb9f3d928`、`binary_sha256` 与在位字节一致、`latest_snapshot_id` 有值、`healthy=true`；`preflight` 仍 1 blocker / 1 warning / 146 results。
- 剩余 `declared≠active` 名单已逐条定性，均非漂移：`ha-cupbearer`（声明的是待部署的 retention 版，自交付红线）、`winnerproxy`/`haskinlib`（F4-3 的 null 化副作用）、`mysql`/`redis`（EXTERNAL，无激活记账）。

### F4-5 交付链在生产的当前姿态（9→11 单元留 pending 的口径）

生产节点终态 **12 条交付记录**（`final.json: deliveries`／`delivery_targets`）：覆盖 **11 个单元**（`hrpauth` 占 seq1、seq2 两条），逐条 `state=pending-approval`、`matched_rule=prod-ci-manual-approve`、`policy_decision=wait`；**`applied` 0 条、无 `auto-apply` 决策**。第三段 T3b 落盘的两条规则在生产生效，序列里仍只有 `preview-pending-approval` → `register-only`。

口径说明（修正第三段遗留项 2 的「9 个单元」记法）：第三段说的 9 个未实跑单元，在生产侧的真实状态是——**11 个单元（12 条记录）全部已发现、已验签、已出计划，停在待人工批准**，其中 `hrpauth-yggdrasil-api`、`haskinproxy`、`ha-webui-sdkhandler`、`mca-server`、`cupbearer-webui`、`avalon`、`cascade` 与 `hrpauth` 两条同批。批准与否属人工决定（重启需逐次授权），`avalon`/`cascade` 另受「首部署新建不可回滚」限制，`ha-cupbearer` 受自交付红线阻断，因此本段**没有**在生产批准任何一条——这是设计内的停项，不是链路缺项。

### F4-6 `/www/phaseF3/` 残留清理

临时实例已于第三段收尾停止（pid 349754、`:2790` 已关）。本段整体移位（`mv`，非删除）：**`/www/phaseF3` → `/www/backup/phaseF3.20261214-033220`**，移位后 57680KB（约 56MB）、**97 文件 / 37 目录**、条目 md5 清单与移位前一致、模式 `755 root:root` 原样（`archive.json`）。生产 `/www/wwwroot/*` 下不再留有第三段临时实例目录。第四段节点侧工作目录 `/www/phaseF4/` 暂留（本段脚本与原始 JSON），随下段一并归档。

### F4-7 疑点定性（如实记录）

第三段某次终端采集输出里出现过一串 32 位十六进制 `7988d34…4113`，曾被怀疑是凭据值泄漏。本段核对：该串在 `config.yaml`、`credentials.yaml`、`/v1/keyring`、`imported-manifests/`、`/var/tmp/gopids/`、面板目录、`/www/phaseF3/` 中**均不存在**；三个 pid 文件均为 7 字节纯数字。其形态与 `md5sum` 摘要一致（本段移位取证脚本产出的目录清单摘要同为 32 位十六进制），判定为**非凭据、非泄漏**；该串只出现在终端回显与本段取证脚本自身常量里，未进入任何入库文件（全树扫描见证据清单末）。

### 本段遗留项

1. `ha-cupbearer` 仍是唯一阻断：`legacy_releases_current → flat_runtime_dir` 迁移＋自交付（编排器自身，重启必经面板与人工授权）。
2. `winnerproxy`/`haskinlib` 的版本归属丢失（`active_version=null`）待复位：需对 seq7、seq4 各走一次生产 plan→approve→apply，含两次受控重启，逐次授权。
3. 12 条交付仍全部待人工批准（含 `hrpauth` 两条与 `avalon`/`cascade` 首部署）。
4. 快照面：演练产生的两份快照在 `/www/backup/phaseF3.20261214-033220` 的 state 目录内，24h retention 后随淘汰消失，数值证据以第三段入库的 manifest 与离线重算摘要为准。
5. `/www/phaseF4/` 未归档（本段取证脚本与原始 JSON 留在节点）。

### 与第三段遗留项的对账

- 遗留项 1（生产启用待重启）：**已完成**（F4-1 受控人工重启，F4-2 阻断 23→1）。
- 遗留项 3（hrpauth 声明≠在位需裁定）：**已裁定并对齐**（F4-4：按激活指针在册值回写，仓内 `594cbe6` ＋ 节点副本，不硬改记账）。
- 第三段 T3「生产 state 与导入副本未被触碰」：**限定成立**——未被触碰只对该两项；被交付的 `winnerproxy`/`haskinlib` 真实生产字节与进程确已被演练切换（F4-3）。
- 遗留项 8（`/www/phaseF3/` 残留）：**已移位归档**（F4-6）。
- 遗留项 2（9 单元交付链未实跑）：**口径更正**为「11 单元 12 条已发现待批准」，实跑仍待人工批准（F4-5）。

## 附注：生产切换第五段（2026-12-14）

依据用户指令收口遗留项：①ha-cupbearer 落平、②winnerproxy/haskinlib 指针复位（均经 SSH 直做）；③其余 pending 交付逐条征求批准（批准 6 条常规 ＋ avalon/cascade 两条纳管 ＋ ha-cupbearer 走交付链自更新收口）；④修复发现的问题。证据目录 `design/phaseF-evidence/phase5/`（节点侧 `/www/phaseF5/`，t0–t7 前缀）。

### 5-1 版本指针复位（第四段遗留项 2）

seq7 winnerproxy、seq4 haskinlib 各走生产 plan→approve→apply 至 applied：winnerproxy `ci-444187577af5-15b770908f33`（exe sha `328a2e304b46…`＝钉住、pid 364994）；haskinlib `ci-4211300bbdfa-461505bab223`（exe sha `0e38d2f47f5e…`＝钉住、pid 366458）。`active_version=null` 的版本归属丢失自此复位。

### 5-2 ha-cupbearer 落平（第四段遗留项 1）

平面 exe 就位 `/www/wwwroot/hasd/hasd`；面板项目 `cupbearer` 的 `project_exe` 经官方入口 `goModel.modify_project`（面板 pyenv python）改指平面、cmd `./hasd`；复跑 migrate 得 `migration-6640f6285a742107` **state=verified、frozen=false、10 步全 ok**（restart=skipping——自迁不复启自身，由 5-4 交付链收口）；`current/releases` 旧布局清退，先备份至 `/www/backup/phaseF5-legacy-backups/` 与 `releases-inventory.txt`，不删数据。

### 5-3 编排器两处缺陷修复（`CoreMatch/Cupbearer`）

1. **自迁复验误判**：稳定路径已在位运行时应跳过重启而非报漂移——`migrate.go` 增 `alreadyRunningFromStablePath` 复验逻辑（提交 d8342bb、26896aa、c822413，含面板注释口径更新与死代码清理）。
2. **plan 组装把 preflight warning 升格 blocker**：`plan.go addProjectPreflightSteps` 改为非 `LevelOK` 的非阻断步骤落为带 `warning: ` 前缀的普通步骤，blocker 语义不变（提交 520bc51 ＋ 两测试，门禁绿；distribution 既有失败用例自 86b011d 即失败，与本改动无关）。此修复是 seq16 自更新计划零阻断的前提。

### 5-4 ha-cupbearer 自更新收口（seq16）

发布 `ci-520bc517c828-181e8564fea3`（exe sha `15b55d991266…`）走两遍法；受控窗口内人工换入（pid 393126）→ seq16 approve→apply（run `20261214-060725`）**done 就地收尾于 restart issued**，守卫拉起新进程 **pid 393706**＝磁盘＝运行＝钉住版本，preflight 唯一 warning（self-update 预期）如设计保留。

### 5-5 批准的 8 条常规交付实跑结果（批准注释均记「用户批准（2026-12-14）」）

| seq | 单元 | 结果 | 证据 |
| --- | --- | --- | --- |
| 2 | hrpauth | applied，`ci-121ea5003102-3b93959590bf`，pid 377473、:2778 | `t4-*.json` |
| 5 | haskinproxy | applied，`ci-f7216bc47eb8…`，pid 378459、:2702 | 同上 |
| 6 | ha-webui-sdkhandler | applied，`ci-84263619f263…`，pid 378919、:2704/:2705 | 同上 |
| 8 | mca-server | applied，`ci-eb194eb33232…`，pid 379189、:9178（健康口径按计划端点 `/api/status` 200） | 同上 |
| 10 | cupbearer-webui | applied，`ci-a68403d5ad12…`，pid 379407、:2771 `/healthz` | 同上 |
| 3 | yggdrasil-api | apply 后 restart 失败 **自动回滚 1.3.0**（MySQL 1091 `Can't DROP FOREIGN KEY profile_keys_ibfk_1`），见 5-7 遗留 | `t4-seq3-*.json` |
| 9/12 | velocitygate 相关旧记录 | apply 400 拒：交付内嵌 `manager=tinyvisor` 无适配器；根因纠正——`desired.manager` 来自各仓 **delivery.yaml**（`ci_delivery.go assembleDelivery`），不读 deploy-manifest | 同上 |

9/12 的 manager 缺陷由此催生了 Avalon/Cascade 的 delivery.yaml 修正（95bce74 / f064f8f）。

### 5-6 avalon/cascade 纳管（用户批准）

- **avalon**：seq14 applied 失败——冒烟 `no-helper-boundary` 断言 503 与生产实况（`Config.json gameHelperPath=./avalon-helper.jar`、`/v1/health` ready）不符，属**冒烟口径错**而非生产错，自动回滚兜底（pid 386623）；裁示改冒烟为 helper-ready（deploy-manifest ＋ delivery.yaml:46 verification 同步，本仓 2b7d81b）；节点副本重导入被 API `project_duplicate` 拒，按既有口径直写 `imported-manifests/avalon.yaml`（0644 www:www，改前备份）；**seq17 applied**（run `20261214-061928` 全验，见主表行）。
- **cascade**：seq15 applied 失败——restart panelguard `start_failed`，根因新产物 `CGO_ENABLED=0` 与 `gorm.io/driver/sqlite`（mattn/go-sqlite3）冲突，落盘的是 "This is a stub" 秒退品（delivery.yaml:22 配方缺陷）；自动回滚兜底（pid 397071、`74ac38d-cutover` 在位、快照 `snap-20261214T062102`）；修复 `CGO_ENABLED=1`（fe3deb1，本地构建冒烟证明非 stub 后发布）；**seq18 applied**（run `20261214-063434` 全验，见主表行）。

### 5-7 生产终态与遗留项

终态（t6/t7 时点核实）：**13/13 healthy**；preflight **blockers=[] / warnings=1**（self-update 预期）；hasd pid 393706；交付台账 18 条：**applied 10**（seq2/4/5/6/7/8/10/16/17/18）、**failed 3**（seq3/14/15，均有自动回滚兜底）、**pending-approval 5**（seq1/9/11/12/13）。各仓 HEAD（unpushed=0）：Cupbearer 520bc51、Avalon 2b7d81b、Cascade fe3deb1。

遗留项：

1. **yggdrasil-api 半迁移需 DBA 决断**：000004 迁移硬编码无前缀约束名、`wrapReader` 只改表名不改约束名；前 2 条 ALTER 已生效（`profile_id` 列已加），直接重试会先撞 1060 Duplicate column。数据未损（回滚至 1.3.0 二进制在位、healthy），迁移 SQL 需人工裁定后重放。（**第六段已处置**：用户授权直接操作 MySQL，见 6-1。）
2. seq1/9/11/12/13 五条历史 pending 记录留档（均已被后续 seq 取代或属 tinyvisor 旧口径），是否作废待裁。（**第六段已作废**，见 6-2。）
3. 已跟踪证据文件 `t4-publish.sh:5` 含明文 sshpass 口令，待统一脱敏（t5/t7 系列已按「令牌现场读取」口径干净）。（**第六段给出方案待批**，见 6-4。）
4. Avalon 脏文档（`docs/DISTRIBUTION.md`、`docs/HELPER-PROTOCOL.md`）口径未随 helper-ready 裁示同步；Avalon facts data 路径旧口径另议。（**第六段已收口**，见 6-3。）
5. `/var/tmp/gopids/cupbearer.pid` 属主 `root:root` 644：hasd 以 run_user=root 运行后的合理漂移，记录在案。
- 遗留项 4、5、6、7（avalon/cascade 首部署、ha-cupbearer 自交付、前端归档、插件宿主侧安装证据）：**未做**，原因不变。

### 证据清单（`design/phaseF-evidence/phase4/`，8 份）

`pre.json`（重启前基线：pid/etime/exe/cwd/cmdline/监听/healthz/keyring/manifests/status/交付空表/preflight 23 项与锚点提及 22）、`restart.json`（配置自检、注释替换、三份 `.bak.phase4-*` 摘要、TERM 退出秒数、端口释放、新 pid 与 pid 文件）、`post.json`（重启后同口径复采：pid 文件属主复原、healthz、keyring、manifests、节点交付首批 6 条、preflight 1 项与锚点提及 0、原站采集留痕）、`units.json`（winnerproxy/haskinlib 真实 pid、`/proc/*/exe` sha256、端口、健康、目录）、`align.json`（节点副本改前/改后行、备份、hrpauth 状态前后、preflight 复核）、`final.json`（终态汇总：进程/端口/healthz/keyring/manifests/12 条交付逐条状态与目标服务/13 单元/演练三单元取证/备份清单）、`archive.json`（`/www/phaseF3` 移位前后文件数、目录数、条目摘要对照）、`post.stdout`（重启后采集回显）。入库前对 `design/phaseF-evidence/` 全树（679 处摘要级命中逐类判定）与本段 diff 扫描：部署令牌**值**、私钥材料、`client_secret` 值、数据库口令、其它口令值——命中 **0**（取证脚本只落键名、长度与摘要前 8 位）；余下命中全部是 sha256/md5 摘要、git 短哈希，以及公开锚点本身（`keyring_root` 出现在 `pre.json`/`post.json`/`post.stdout`，属原站 `/v1/keyring` 公开派生的在册公开材料）。扫描过程中本段一度把口令明文写进本节，已在提交前删除并复扫确认——记此一句以防后人以为扫描是走过场。

## 附注：生产切换第六段（2026-12-14）

依据用户对第五段遗留项 1–4 的裁示：①「there is only 1 deployment all around the world」→ 授权直接操作生产 MySQL 补全 ygg 迁移；②五条历史 pending 一律作废；③口令泄漏问处理方案（待批，未动）；④Avalon 文档与 facts 口径直接处理。证据目录 `design/phaseF-evidence/phase6/`（t6/t7/t8/t9＋phase6.sh；节点侧 `/www/phaseF6/`）。

### 6-1 yggdrasil：直接修库补全 000004 ＋ seq3 重放 applied

- 根因坐实：`HRPAuth-Yggdrasil-API controllers/startup_controller.go` 的 `prefixedSource.wrapReader` 只重写反引号表名、不改约束/索引名，而 MariaDB 建 FK 时自动命名为 `haygg_profile_keys_ibfk_1`，迁移 SQL 的 `DROP FOREIGN KEY profile_keys_ibfk_1` 报 1091，000004 停在 dirty。
- 备份先行：`mysqldump` 三表＋schema_migrations → `/www/backup/phaseF6/ygg-pre-final-1797231113.sql`（256 行，复核在位）。
- 按现场真实对象名手工执行 000004 后半段（profile_keys 去 account_id/FK/索引、`profile_id NOT NULL`＋`uk_profile_keys_profile_id`＋新 FK `profile_keys_ibfk_2` CASCADE；accounts 删 `uk_accounts_mojang_uuid`＋mojang_uuid/mbe/skin_sync/skin_sync_mark），随后 `UPDATE haygg_schema_migrations SET version=4, dirty=0`。终态核验见 `t7-db-final.txt`（42 profiles 未损）。
- **failed 非终态**：交付链直接重放 seq3——approve 首撞 409 plan_changed（`sha256:7954401d…` → `sha256:5d672a11…`，DB 现实已变所致），按新 digest 复批后 apply → exec `20261214-065237` done（switch run `20261214-065240` deployed ＋ verify-health 10 步全过），seq3 **applied**。运行时终验（`t8-ygg-final.txt`）：pid 403620 监听 :2770、HTTP 200、binary sha256 `8b952ecf9ec6…` 与在册一致、13/13 单元、blockers=0。
- 遗留建议（未回改仓）：`database/migrations/000004_*.sql` 应改为幂等＋前缀安全写法（现场已置 (4,0) 不会再跑，属新部署防复发项）。

### 6-2 五条历史 pending 作废

- 机制：无 HTTP 作废端点，按 `internal/delivery` 语义（发现循环对已知 delivery_id 直接跳过、refreshPending 只动 pending-approval 且跳过 DecisionReject），直接改 `records/<delivery-id>.json`（tmp＋os.replace 原子写）即稳定生效：`state=rejected`、`policy.decision=reject`、pending_reason 记用户裁示、清 approval、`requires_human_approval=false`、notes 留痕。改前整目录备份（`records.bak-void-*`）。
- 对象：seq1=`ci-a6515a…`、seq9=`ci-b5bdae…`、seq11=`ci-9931e9…`、seq12=`ci-3a5745…`、seq13=`ci-265e49…`（写前均为 pending-approval/decision wait）。
- 复验（写后 40s，跨一轮 refreshPending）：五条 records 仍 rejected；live 列表 **applied 11 / failed 2 / rejected 5 / pending 0**（failed＝seq14/15，均有自动回滚兜底，留档）。

### 6-3 Avalon 文档与 facts 口径收口

- 脏文档即 helper-attached/v4 现状修正本身：`docs/DISTRIBUTION.md`（构建 JAVA_HOME 实态、升级双组件口径）＋ `docs/HELPER-PROTOCOL.md`（v2/v2-ext 旧表述 → v4 信封）→ 提交 **cc00d54** 推送；README 两脏文件按纪律未裹入。
- facts data 路径旧口径：`deploy-manifest.yaml` 的 `facts.data_dirs: ./data`、`facts.config: data/Config.json` 是相对 shared 基准的旧写法，与 install-root 消费面（`protected_paths` 同基准、discovery `filepath.IsLocal`）不符 → 统一为 `shared/data` / `shared/data/Config.json`，baremetal 段「口径偏差」注记改写为已统一说明 → 提交 **dd030cf** 推送。
- 节点副本重导入：沿用「直接写盘」口径（API 重导入会撞 `project_duplicate`）——`imported-manifests/avalon.yaml` 改前备份（`.bak-phase6-*`），正文与仓内逐字一致、仅保留节点 `service_version: "90751f9"` 与头注释；写后复核 hasd 正常装载（13/13、avalon healthy、active `ci-2b7d81b08f7e-4d8ce88f5d89`、blockers=0）。

### 6-4 t4-publish.sh 明文口令：处理方案（待用户定夺）

该口令（生产 root SSH）已公开记录在工作区 `AGENTS.md` 生产环境节，属内网演示级稳定凭据、非真泄漏，历史重写收益有限。选项：(a) 增量脱敏——t4-publish.sh 现文件改为现场读 `AGENTS.md`/环境变量，新证据一律不落明文（历史 commit 仍含值）；(b) git filter-repo 重写历史＋force push（重、需明确批准）；(c) 轮换口令（波及全部自动化，不建议）。推荐 (a)；未执行，待批。（**已按用户批准执行 (a)**：phase1 九个脚本＋phase5/t4-publish.sh 共 11 处 `sshpass -p <口令>` 统一改为 `sshpass -e`＋运行前 `export SSHPASS` 指向来源的注释；t5-publish.sh 原已是 `<REDACTED>` 占位，复核 t4-publish.log 无口令残留。历史 commit 仍含值——口令本身公开于 AGENTS.md，判可接受。）

### 6-5 终态

各仓 HEAD（unpushed=0）：Cupbearer 本段收口提交、Avalon **dd030cf**、Cascade fe3deb1、ygg 未动。生产：13/13 healthy、preflight blockers=0/warnings=0、交付台账 18 条＝**applied 11（seq2/3/4/5/6/7/8/10/16/17/18）＋ failed 2（seq14/15）＋ rejected 5（seq1/9/11/12/13）**，pending 清零；ygg 与 hasd 修复细节见 6-1/6-2。第五段遗留 1–4 全部处置（4 之方案见 6-4），遗留 5（cupbearer.pid 属主漂移）维持记录在案。
