# T5 任务C：seq3 hrpauth-yggdrasil-api 自动回滚根因复盘

取证时间：2026-12-14 05:40–06:00 UTC（节点 www.lan）。全程只读：仅 `SELECT` /
`SHOW CREATE TABLE` / `information_schema`，无任何 ALTER/DROP/INSERT/UPDATE。

## 0. 现场编号更正

任务书写作 “run 20261214-045421”。编排器里实际的运行 id 是
**20261214-045424**（`/api/v1/deploy/runs/20261214-045424`，state=done，
hrpauth-yggdrasil-api outcome=**rolled-back**，active_version 回到 **1.3.0**）。
045421 这个 id 在 runs 列表里不存在（`GET /api/v1/deploy/runs/20261214-045421` → 404）。
其余描述（restart 步失败、面板 start_project 报 Error 1091、自动回滚到 1.3.0）与记录一致。

证据：`/www/phaseF5/t5-ygg-run-20261214-045424.json`。

## 1. 失败点（编排器原文摘录）

```
resolve  ok  grail haygg/ci -> version ci-23ebd484a8cb-280f227b1c04
artifact ok  stage grail into cupbearer storage (sha256 8b952ecf9ec6, changed=true)
snapshot ok  baseline snap-20261214T045425-78288accc5 captured from 2 protected path(s)
verify-unit ok
activate ok  HAygg -> installed (same-volume rename, previous 1.3.0)
ensure-script ok
restart  FAIL  restart: panelguard: start_failed（面板 start_project 失败）
   ... ALTER TABLE `haygg_profile_keys`
         DROP FOREIGN KEY `profile_keys_ibfk_1`, ...
   details: Error 1091 (42000): Can't DROP FOREIGN KEY `profile_keys_ibfk_1`;
            check that it exists
auto-rollback        ok  restored 1.3.0 via same-volume rename
auto-rollback-verify ok  previous release passed health and smoke checks
```

即：新版 HAygg 启动期自动迁移（`main.go::main` → `StartupController.EnsureMigrations`）
在 `database/migrations/000004_profiles_identity.up.sql` 第三条语句上失败，进程没起来，
restart 步判失败 → 守卫按声明回滚到 1.3.0，回滚后健康+冒烟通过（这点与 avalon 不同，见任务A）。
当前在位进程：pid **378037**（04:54:31 启动），监听 `*:2770`，编排器记账
active_version=1.3.0、binary_sha256 非空、healthy。

## 2. 库表现状（只读取证，库 `hrpa`，表前缀 `haygg_`，服务端 11.8.9-MariaDB）

配置来源：`/www/wwwroot/hay/config.yaml` → `database.name: hrpa`、
`database.tablePrefix: haygg_`（只读读取，未修改）。

`haygg_profile_keys`（`SHOW CREATE TABLE`）：

| 项 | 现值 |
|---|---|
| 外键约束名 | **`haygg_profile_keys_ibfk_1`**（`account_id` → `haygg_accounts.id` ON DELETE CASCADE） |
| 迁移要 DROP 的名字 | `profile_keys_ibfk_1` ← 库里不存在，故 1091 |
| 列 | `account_id` 仍在（NOT NULL）；`profile_id varchar(32) NULL` 已加上（第 10 列） |
| 索引 | `uk_profile_keys_account_id` 仍在；`uk_profile_keys_profile_id` 不存在 |

同库其它 haygg 表的外键全部是 `<带前缀表名>_ibfk_N` 形态：
`haygg_profiles_ibfk_1`、`haygg_tokens_ibfk_1/2`、`haygg_profile_properties_ibfk_1`、
`haygg_sessions_ibfk_1`。其中 `haygg_profile_properties` / `haygg_sessions` /
`haygg_tokens` 的 CREATE_TIME 仍是 2026-12-06 06:01:49（本次没被 ALTER 重建），
说明它们从建出来就是这个名字。对照同一库里显式命名的约束被原样保留：
`webauthn_credentials.fk_webauthn_credentials_user_id`、
`oauth2_service_credentials.fk_service_credential_client`。

结论：这台 MariaDB 认显式约束名；haygg_* 表上的约束名一律等于“表名+_ibfk_N”，
即它们**不是**由本仓 `000001_init.up.sql` 里写的
`CONSTRAINT \`profile_keys_ibfk_1\`` 建出来的（若是，SHOW CREATE 应显示该原名）。
生产 `hrpa` 库的 haygg_* 表是在 2026-12-06 06:01:49 那一秒与 `users`、`oauth2_*`、
`hasl_*`、`deleted_accounts`、`schema_migrations_legacy` 一起被同一次 provisioning
（导入 dump 或统一建表脚本，建表时未指定约束名）落地的；`000001` 用的全是
`CREATE TABLE IF NOT EXISTS`，跑上去只是空转并把版本记成 1，故版本表与真实
DDL 来源本来就不同源。

## 3. 迁移为何在“现有库”上必然失败

1. **约束名不是幂等问题，是名字对不上。** `000004.up.sql` 硬编码
   `DROP FOREIGN KEY \`profile_keys_ibfk_1\``。这个名字来自 `000001` 里自定的
   无前缀命名，而生产库里真实名字带表前缀（`haygg_profile_keys_ibfk_1`）。
   任何以 `tablePrefix` 运行、且表由“未命名约束”路径落地的实例，这条 DROP 都找不到对象
   → MySQL/MariaDB Error 1091。与数据多少无关（`haygg_profile_keys` 是空表也照样失败）。
2. **前缀改写器只改表名，不改约束名。** `controllers/startup_controller.go::prefixedSource.wrapReader`
   只做 ``strings.ReplaceAll("`profile_keys`", "`haygg_profile_keys`")`` 这类反引号整词替换，
   `` `profile_keys_ibfk_1` `` 不在替换范围。所以错误信息里出现“表名已加前缀、
   约束名没加前缀”的混排——这正是本次报错的样子，也是设计层面的坑：
   **凡按名字引用约束/索引的迁移，在前缀模式下都不可靠。**
3. **迁移顺序也放大了问题。** `000004` 的第 1、2 条先对 `haygg_profiles`、
   `haygg_profile_keys` 做了 ADD COLUMN（CREATE_TIME 被刷新到 04:54:27 / 04:54:28，
   即这两条确实执行了），第 3 条才 DROP 约束失败。MySQL DDL 非事务，前面的改动不会回滚。

## 4. 连带发现：回滚把版本表“洗”干净了，库里留下半迁移状态

`haygg_schema_migrations` 现为 `version=3, dirty=0`，UPDATE_TIME 2026-12-14 04:54:31。
原因：失败时 golang-migrate 记的是 `dirty=4`，但回滚后重新启动的旧版 HAygg
（内嵌迁移到 3；`strings /www/wwwroot/hay/HAygg` 里没有 `000004_profiles_identity`）
走到 `EnsureMigrations` 的 “post-squash” 分支：`dbVer(4) > maxVer(3)` →
`m.Force(3)`，于是 dirty 标记被抹平。

留下的状态是“版本说 3、schema 已经吃了 000004 的前两条”：

- `haygg_profiles` 已有 `mojang_uuid / mbe / skin_sync / skin_sync_mark / is_default`；
- `haygg_profile_keys` 已有 `profile_id`（但仍是 NULL 可空、无 `uk_profile_keys_profile_id`）；
- `haygg_profile_keys.account_id`、`uk_profile_keys_account_id`、
  `haygg_profile_keys_ibfk_1` 仍在（第 3 条整体未生效）；
- `haygg_accounts` 的 `mojang_uuid / mbe / skin_sync / skin_sync_mark` 仍在（第 5 条未执行）。

**因此现在直接重试同一交付不会回到 1091，而是先在第 1 条撞
`Error 1060 Duplicate column name 'mojang_uuid'`。** 这一条决定了修复不能只是
“把约束名改对”，必须整体幂等或走单独修复迁移。

（`Force` 抹掉 dirty 本身是这次事故被掩盖的关键环节：旧版二进制在回滚后
顺手改写了版本表，运维侧看不到“迁移失败在 4”的痕迹。）

## 5. 建议（本任务不落生产写、不改代码，理由见末尾）

按稳妥程度排序，需要 owner/DBA 决断：

1. **首选：把 `000004` 改成“约束名不硬编码 + 全语句幂等”**，仍走服务启动期自动迁移。
   - 约束名从 `information_schema` 现场取。前缀改写器是纯文本替换，所以
     `TABLE_NAME = REPLACE('\`profile_keys\`', '\`', '')` 这种写法会被自动改写成
     `haygg_profile_keys`，可在带前缀/不带前缀两种库里都成立；
   - 用 `SET @sql = CONCAT(...); PREPARE; EXECUTE; DEALLOCATE` 组装
     DROP FOREIGN KEY / ADD UNIQUE / ADD CONSTRAINT；ADD COLUMN 一律先查列是否存在；
   - 顺带把 `.down` 里同样硬编码的 `profile_keys_ibfk_1 / profile_keys_ibfk_2` 改掉；
   - 需要一套真库回归（当前 `database/migrations` 没有任何迁移测试，
     `grep -l EnsureMigrations *_test.go` 无命中）。
2. **次选：保留 `000004` 给全新库，另加 `000005` 专治现状**（生产库列已加、约束名不同、
   accounts 未清理）。前提是 `000005` 同样幂等，否则新库跑 4→5 会二次翻车。
3. **兜底：DBA 手工把 `hrpa` 对齐到 000004 目标态再 `Force(4)`**。这是生产写操作，
   必须单独批准；且 `000004` 末尾会 DROP `haygg_accounts` 的身份列（42 个账号、
   42 个 profile 的现网数据），删列前需要先确认 Model B 之后没有其他服务读这些列。
4. 无论选哪条，建议同时收掉“旧版二进制回滚后 Force 抹掉 dirty”这个行为，
   否则失败态在生产里不可见。

**为什么本任务不直接改代码**：根因不只在“缺存在性检查”，还牵扯生产库已处于
半迁移态（数据状态依赖）、需要 DROP 现网身份列（DBA 决断）、以及“前缀模式下按名字
引用约束”这条全局约定的取舍；改法要同时覆盖 MariaDB 与 MySQL 两种方言，
且缺迁移层测试。属于任务书里“根因复杂”那一档，故只落现场与建议。

## 6. 操作自记（如实记录）

- 为取证据在节点上执行过 `./HAygg -v`（本意只读版本号）。该二进制无 `-v` 分支，
  进程随即被 `head -3` 的 SIGPIPE 终止，`ps` 复核现仅存 pid 378037 一个 HAygg 实例，
  监听 `*:2770` 正常。为确认没有副作用，重跑同一份只读取证脚本并逐行 diff：
  `t5-ygg-db-survey-first.txt` 与 `t5-ygg-db-survey-recheck.txt` 完全一致
  （版本表仍 3/dirty=0、约束与列集合未变、行数 42/42/0 未变）→ 无 schema/数据漂移。
  以后对生产二进制一律只用 `strings` 取信息，不再直接执行。

证据文件：`t5-ygg-run-20261214-045424.json`、`t5-ygg-survey.sql`、
`t5-ygg-db-survey.txt`（含 first/recheck）、`t5-ygg-rootcause.md`（本文件）。
