# T5 任务A：avalon（seq14）apply 失败现场复盘

取证时间：2026-12-14 05:35–06:00 UTC（节点 www.lan）。全程未改任何清单/配置/数据，
只读探测（`/proc`、`ss`、`curl GET`、`ls -l`、`ps`）+ 编排器 API。

## 0. 一句话结论

清单口径修复**已生效**（blockers 归零、approve 200、plan 无阻断），apply 失败点换成了
另一个已存在的形态漂移：生产 avalon 现在是**接上 helper 的形态**，而 `deploy-manifest.yaml`
的冒烟第 1 条 `no-helper-boundary` 断言 `/v1/health` 必须 503。该断言按其**自身注释**的规定
在形态变更后必须由清单同步更新（"不允许静默漂移"），属于 owner 决断，操作员不擅自改口径，
故任务 A 停在 apply 失败、生产已自动回滚到原在位版本且健康。

## 1. 交付与运行链路（全部 HTTP 码）

| 步骤 | 结果 | 关键值 |
|---|---|---|
| `grail ci --publish`（第 1 遍） | 失败（工具缺陷） | `GET /v1/projects/avalon/channels/ci/resolve -> 401: channel ci requires read credentials`（`Grail/ci_publish.go:87` 用发布客户端回读） |
| `grail ci --publish`（第 2 遍） | 成功 | 命中 `build identity is already published → skipped` 分支，提交交付 `ci-d8143b1e2c11bcddd873b8df1cb8cc9ccadaeef4` |
| 节点发现 seq14 | `GET /api/v1/deploy/deliveries/<id>` → 200 | state=`pending-approval`，pin=`ci-95bce74245a9-01625cb47bfc`，sha256:`6abd8b26433f43aec05ebe13f7d0843ede3bad7ce356883dc657014d05ade03d`，**plan.blockers = []** |
| approve | **200** | plan_digest `sha256:e77940f2abeb4b15e3dc10f721b3b3fdd6a0d27daa31391be2353fe3ec14bcf7`，409 重试次数 0 |
| apply | **202** | run id `20261214-053629`（任务书说 300s 发现，实测本次已发现） |
| run 终态 | `GET /api/v1/deploy/runs/20261214-053629` → 200 | state=**failed**，outcome=**failed**（内部已 auto-rollback），active_version=**90751f9** |

`/www/phaseF5/t5-seq14.json`、`t5-seq14-run-final.json`、`t5-seq14-delivery-after.json`。

## 2. run 20261214-053629 步骤原文（12 步，10 通过 2 失败）

```
resolve              ok   grail avalon/ci -> version ci-95bce74245a9-01625cb47bfc
artifact             ok   stage grail into cupbearer storage (sha256 6abd8b26433f, changed=true)
ensure-shared        ok   /www/wwwroot/avl/shared
snapshot             ok   baseline snap-20261214T053629-23f2d21526 captured from 1 protected path(s)
verify-unit          ok   runtime dir /www/wwwroot/avl
activate             ok   avalon -> installed (same-volume rename, previous 90751f9)
ensure-script        ok   skipped (panel guard owns the launcher)
restart              ok   restart via panel guard avalon (pid 386556)
health               ok   probe until healthy
smoke                FAIL smoke: smoke "no-helper-boundary": expect status 503, got 200
auto-rollback        ok   restored 90751f9 via same-volume rename
auto-rollback-verify FAIL smoke "no-helper-boundary": expect status 503, got 200
```

即：新产物**部署与健康都过了**，只有冒烟第 1 条不过；回滚后旧版仍在同一条冒烟上过不了
（`auto-rollback-verify` 复跑同一组冒烟）→ 失败与本次产物无关，是环境形态与清单断言不符。

## 3. 生产形态取证（为何 503 变 200）

- 清单断言（`rw/Avalon/deploy-manifest.yaml:58`，节点副本
  `/www/wwwroot/hasd/data/deploy/imported-manifests/avalon.yaml:59`，同值）：

```yaml
- name: no-helper-boundary
  method: GET
  path: /v1/health
  expect_status: 503
  assert: { contains: BACKEND_NOT_READY }
```

  清单自己的注释写明该断言成立的前提是**无 helper 形态**，并预告了今天的情况：
  「若将来接上 helper，此冒烟会失败——届时形态已变，清单必须同步更新，不允许静默漂移。」

- 现场实测（只读）：
  - `/www/wwwroot/avl/shared/data/Config.json` → `gameHelperPath = ./avalon-helper.jar`
    （另有 `cascadeEnable=True`、`cascadeControlAddr=127.0.0.1:5125`、`cascadeBackendId=avalon-backend-a`）
  - helper 在位：`/www/wwwroot/avl/shared/avalon-helper.jar`（2026-12-07 15:07:30，23314466 B）
  - 进程树：`avalon` pid **386623**（05:36:39 起）→ 子进程 java pid **386632**
    `java -jar /www/wwwroot/avl/shared/avalon-helper.jar`
  - `GET http://127.0.0.1:5125/v1/health` → **200**
    `{"backendId":"avalon-backend-a","playerCommandCatalog":"456baf31…","status":"ready"}`
  - `GET /v1/rooms` → **200**，`rooms[0]` = `GW01 / Avalon / Crossing Large (10p)`，
    **`players: 0`、`inGame: false`**（空场也 ready）→ 健康面已不是"无 helper 恒 503"的老口径。
  - 监听：`127.0.0.1:5125`（control）与 `*:5124`（game）部署前后都在听。

## 4. 漂移时间窗（能定到多细）

- 2026-12-09 当天全部 avalon 运行的 smoke 都是 ok（`/www/wwwroot/hasd/data/deploy/runs/`）：
  `20261209-155207`(dae325b)、`20261209-223812`(dae325b-cutover)、`20261209-224136`(fbe37c9)、
  `20261209-224945`(ec14d00) → 断言当时成立。
- helper jar 落地时间 2026-12-07 15:07:30 早于上述运行，说明"jar 存在"本身不是充分条件，
  真正翻转的是**运行期 ready 语义**（配置生效/helper 连上后控制面把 ready 置真）。
- 精确变更时刻无法从节点证据定死：`Config.json` 每次启动被 avalon 重写（实测 mtime
  2026-12-14 05:36:39），avalon 只保留 1 个快照（`snap-20261214T053629-23f2d21526`，
  其内 Config.json 已是 `./avalon-helper.jar`），无更早副本可比对。
  → 可靠区间：**2026-12-09 22:49 之后 ~ 2026-12-14 05:36 之前**。

## 5. 回滚后的记账（生产可用，与 preflight 一致）

`GET /api/v1/deploy/status` → 200；`GET /api/v1/deploy/preflight` → 200：

- avalon 单元：`active_version=90751f9`、`declared_version=90751f9`、
  `binary_sha256=fb395f4720b8fb1c79d4ee94cedb6eed4ac1e9b211ffd7c6b8b8159bd59bee67`、
  `latest_snapshot_id=snap-20261214T053629-23f2d21526`（available）、`rollback_available=true`、
  `healthy=true`、`manager=aapanel`
- 在位字节核对：`/proc/386623/exe` → `/www/wwwroot/avl/avalon`，
  sha256 前缀 `fb395f4720b8…` == 记账值（旧版字节未被本次运行破坏）
- 钉住的新产物 sha（`6abd8b26433f…`）已进 hasd 存储与快照保留区，但未在位
- 全局：projects **13/13 healthy**；preflight `blockers=[]`、`warnings=1`、checks 144/145 ok
- 任务书验收口径"active_version=新版本"未达成（新版本被回滚替换掉），如实记录为失败项

## 6. 留给 owner 的两条路（本任务未选任何一条）

1. **改清单口径**（推荐，需 owner 定新不变量）：`deploy-manifest.yaml` 的 `no-helper-boundary`
   已不适用当前形态。要么删掉/反转该断言，要么换成 helper 形态下的真实边界
   （例如 `/v1/health` 期望 200 且 `status=ready`，并另设"未开局不得有游戏监听"类断言）。
   同一改动要同步 `rw/Avalon/delivery.yaml` 的 `verification` 行（L46 写了该冒烟名）
   与节点 `imported-manifests/avalon.yaml`，否则改一处仍会撞另一处。
2. **改回无 helper 形态**：清空 `gameHelperPath` 并重启，让现场回到清单假设。
   这会改变线上开局能力，属生产行为变更，需 owner 明确指示。

注：路径 1 属"清单/交付口径变更"，按 AGENTS.md 与任务红线须先问 owner；本次不改、不再重发。

## 7. 受影响交付记录

- seq14（avalon，本次）：apply 失败已回滚，交付状态见 `t5-seq14-delivery-after.json`
- seq15（cascade，`ci-ec93c5a1ade24a9a4cc86d687e1065666c40ed72`）：**已发布并发现，
  plan 无阻断（blockers=null），但未 approve/apply**——任务书要求"在 A 成功后"，A 未成功。
- seq9 / seq12 / seq13：仍 pending，被 seq14 / seq15 取代（清单口径修复后的重发布版）
