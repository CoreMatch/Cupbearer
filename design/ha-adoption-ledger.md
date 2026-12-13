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
- **生产验收**：目标侧的实际应用结果与回滚验证。本轮全部未做。
- 按规格 8.4，任何生产待切换的项目都必须显示为未完成。**因此下表 13 个项目的整体状态全部是「未完成」**，仓库侧接入只是其中一步。

## 已接入仓库侧的 13 个项目

| 项目 | 仓（分支） | service_id | 交付形态 | 接入提交 | 仓库侧 | 生产验收 | 剩余工作与阻断 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Armorial-Core | `CoreMatch/Armorial-Core`（main） | `hrpauth` | 可提交交付 | ddad34a | 已接入 | 未做 | 见「共同剩余工作」 |
| HRPAuth-Yggdrasil-API | `CoreMatch/HRPAuth-Yggdrasil-API`（main） | `hrpauth-yggdrasil-api` | 可提交交付 | 04ce135 | 已接入 | 未做 | 同上 |
| HASkinLib | `CoreMatch/HASkinLib`（main） | `haskinlib` | 可提交交付 | 153d206 | 已接入 | 未做 | 同上；本仓 CI 目前只有构建步骤，未声明检查命令 |
| HASkinProxy | `CoreMatch/HASkinProxy`（10426） | `haskinproxy` | 可提交交付 | 1d4c4bf | 已接入 | 未做 | 见「共同剩余工作」 |
| HA-WebUI-SDKHandler | `CoreMatch/HA-WebUI-SDKHandler`（main） | `ha-webui-sdkhandler` | 可提交交付 | ff480b0 | 已接入 | 未做 | 同上 |
| WinnerProxy | `CoreMatch/WinnerProxy`（main） | `winnerproxy` | 可提交交付 | ba0666d | 已接入 | 未做 | 同上 |
| MatchCoreArena-Server | `CoreMatch/MatchCoreArena-Server`（main） | `mca-server` | 可提交交付 | 2f8f8d1 | 已接入 | 未做 | 同上 |
| Avalon | `CoreMatch/Avalon`（main） | `avalon` | 可提交交付 | 1d41639 | 已接入 | 未做 | 生产尚未部署：安装根为计划值；清单为 Tinyvisor 通道，项目索引记载生产经 overrides 切到守卫纳管，两处不一致；首次部署是新建动作，不可回滚，`approval_required` 为真 |
| Cascade | `CoreMatch/Cascade`（main） | `cascade` | 可提交交付 | cde80f8 | 已接入 | 未做 | 同 Avalon；另依赖 Avalon 的控制面与游戏口 |
| Cupbearer | `CoreMatch/Cupbearer`（main） | `ha-cupbearer` | 可提交交付（自交付） | 0c8a9f0 | 已接入 | 未做 | 自交付须单独确认：被升级对象就是接收交付的部署端；清单声明经守卫通道重启（面板项目 `cupbearer`），项目索引记载本服务只读、编排器从不重启自己，两处不一致 |
| Cupbearer-WebUI | `CoreMatch/Cupbearer-WebUI`（main） | `cupbearer-webui` | 可提交交付 | 46bfbec | 已接入 | 未做 | 前端静态资产由本服务从磁盘托管、不内嵌；交付版本每个服务只能引用一个产物，交付记录引用的是二进制，前端归档的交付未闭合（已随二进制一同发布签名，尚未被任何交付引用）；README 的本地构建流程缺 ha-ui 依赖安装一步，全新检出上会失败（已在 `delivery.yaml` 注明） |
| MatchCoreArena-VelocityGate | `CoreMatch/MatchCoreArena-VelocityGate`（main） | `velocitygate` | 仅发布（`--no-submit-delivery`） | e953f2e | 已接入 | 未做 | `kind: plugin`：生态内没有可编排的 Velocity 实例，无进程、端口与健康面，不能声明期望配置；宿主侧安装与重载仍由已授权的宿主集成承担 |
| BedwarsRel-MCA | `CoreMatch/BedwarsRel-MCA`（master） | `bedwarsrel-mca` | 仅发布（`--no-submit-delivery`） | b9094101 | 已接入 | 未做 | `kind: plugin`：子服不在编排体系内；构建依赖带外 CraftBukkit jar（仓库根目录已有则直接用，否则从 git 历史按 SHA-256 提取），必须在完整克隆上执行 |

### 共同剩余工作（适用于上表全部项目）

1. **原站项目注册。** 工作区发布脚本注明目前只确认 `hrpauth` 已在原站注册；其余 `grail_project`（`haygg`、`hasl`、`hasp`、`sdkhandler`、`winnerproxy`、`mca`、`cupbearer-webui`）沿用脚本既有名字，`avalon`、`cascade`、`ha-cupbearer`、`velocitygate`、`bedwarsrel-mca` 按清单 `project` 取名。发布到未注册项目会显式报错，注册前无法发布。
2. **目标侧产物来源仍是 `local_path`。** 13 个项目的 `deploy-manifest.yaml` 全部声明 `baremetal.artifact.source: local_path`。部署端在计划期会核对交付钉住的产物与本地清单的 Grail 声明，本地清单不是 `grail` 源时该服务记为阻断项。改成 `grail` 源属目标侧（生产）变更，本轮未做。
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

HA 全量适配**未完成**：13 个项目只完成仓库侧接入，生产验收与切换全部待做；其余 23 个项目尚未接入。
