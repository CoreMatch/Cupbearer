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

HA 全量适配**未完成**：13 个项目只完成仓库侧接入；第一段（F1–F4）已动生产但只做发布、切源与编排器自身升级，**业务服务的生产切换仍未做**；其余 23 个项目尚未接入。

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

### 证据索引（/tmp/phaseF1/）

| 主题 | 文件 |
| --- | --- |
| 原点能力与旧版缺口 | `f0-connect.log`、`f0-origin-capabilities.log`、`f0-admin-endpoint.log`（旧版 `/v1/deliveries` 404）、`f0-origin-projects.log`（注册前 9 项目） |
| F2 注册 | `f2-register.log`（7 个新项目全 200，注册后 16 项目 / seq 17） |
| F3 切源 | `switch_source.py`、`f3-diff-*.log`、`f3-validate-summary.log`（13 PASS）、`f3-commits.log`（13 committed，仅 `deploy-manifest.yaml`） |
| F1 发布 | `f1-publish.sh`、`f1-publish-<项目>.log`、`f1-extra-publish.sh`（Grail 旗标模式 + 面板插件 ZIP）、`f1-published-verify.jsonl`、`final-verify.log`（收尾复核） |
| F4 前后验收 | `f4-pre/`（切换前快照：进程、keyring、13 项目健康、blobs/meta/journal 计数、`states.env.json` 摘要、日志偏移）、`f4-apply.log`、`f4-post/snapshot.log`（同口径后置快照与逐项 OK/DIFF 对照） |
| F1b 交付 | `f1b-delivery.sh`、`f1b-<项目>.log`、`f1b-summary.log`、`f1b-origin-deliveries.json`（11 条，seq 1–11）、`f1b-node-deliveries.json`（节点侧空 = 未启用发现）、`f1b-status.json` |
