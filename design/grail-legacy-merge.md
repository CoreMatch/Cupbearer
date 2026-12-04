# Cupbearer 与 Grail Legacy 合并规格

2026-12-04 · 已确认项目边界、运行方式和迁移要求

## 项目职责

| 项目 | 职责 |
| --- | --- |
| Cupbearer | 接管 Grail Legacy 的产物接收、存储、签名、版本发布、分发和拉取式镜像，并继续负责部署编排、健康检查与回滚。 |
| Grail（新仓库） | 开发环境中的上传客户端。接收已经编译好的文件及其发布参数，提交给 Cupbearer 并报告发布结果。编译和触发部署由各自的流程负责。 |
| Tinyvisor | 独立运行，负责目标机进程监管。Cupbearer 在裸机部署中调用 Tinyvisor。 |

## Cupbearer 运行方式

Cupbearer 交付一个二进制，每个实例通过配置启用所需能力。原站负责写入、签名和发布，镜像从直接上游拉取并提供读取服务，部署功能负责执行部署和回滚。原站和镜像均可服务多个下游镜像。角色可独立运行，也可在同一个实例内组合。纯镜像实例使用根公钥验签，并使用独立的节点身份向上游鉴权。

原站以内容摘要标识产物，负责已发布版本的元数据和渠道状态。镜像保留拉取与验签的能力。Grail Legacy 的渠道和版本撤回能力随服务端职责迁入，具体配置、存储格式与接口可重新设计。

## 发布和部署

1. 开发者在本地编译后，用新 Grail 提交文件及项目、渠道、版本。
2. Cupbearer 原站鉴权，校验参数并计算产物摘要，持久化产物并签名发布元数据。只有原站可以读取版本并下载对应产物时，Grail 才报告发布成功。镜像随后拉取。
3. 同一发布标识和同一组产物的重试返回已有发布结果。相同标识提交不同产物时返回冲突。写入或签名失败时，读取端不得看到半成品版本。
4. 部署由独立操作触发。Cupbearer 固定所选发布版本的产物摘要，按现有编排职责执行部署、健康检查和回滚。目标部署失败不撤销已发布版本。

## 切换范围

当前只有一个部署者，允许一次性切换。Grail Legacy 的**职责**必须由新 Cupbearer 承接。历史产物、版本记录、签名密钥、旧下载地址、API、镜像协议、配置和部署清单均无迁移或兼容要求。允许以空库和新信任链启动，并同步更新现有部署配置、下载方及 MaintenanceView 等受影响调用方。

切换验收可从重新发布实际需要的版本开始。使用新 Grail 向新 Cupbearer 原站发布，核对下载内容和签名，通过镜像验证同一版本，再单独触发一次部署。发布失败和上传重试应保持版本状态一致。部署失败应能回到此前已验证的部署版本。

具体 CLI 参数、HTTP 路由和持久化结构留给实现设计。本规格以已确认的职责、流程和验收结果为准。

## 本地运行

- 原站初始化使用 `ha-cupbearer distribution init --config distribution.yaml --credentials distribution-credentials.json --data-dir ./data/distribution`。在生成的凭据文件中配置 `publish_tokens`，每项包含 `name`、`token` 和 `channels`。使用 `distribution admin project add` 登记项目。
- 单独运行原站或镜像使用 `ha-cupbearer distribution server --config distribution.yaml --credentials distribution-credentials.json`。组合运行使用 `ha-cupbearer --distribution-config distribution.yaml --distribution-credentials distribution-credentials.json`。分发默认监听 `127.0.0.1:2780`，部署 API 使用自己的监听地址。
- 镜像使用 `node.role: mirror`，从 `mirror.upstream_base_url` 指定的直接上游拉取。层级和节点凭据的配置见下节。
- 裸机部署沿用 `baremetal.artifact.source: grail` 的已签名产物来源。将其 `grail.base_url` 指向新 Cupbearer 的分发地址，并配置新原站的根公钥。发布后由部署 API 单独触发。

## 多级镜像

例如 `原站 → A → B → C`，由原站管理员登记 A，A 的管理员登记 B，B 的管理员登记 C。下游始终向自己的直接上游发起增量同步和产物下载。每一级都验证原站签名，再按本地 `mirror.channels` 策略保留产物并发布本地增量。中继镜像缺少字节时，下游会在之后的轮询中重试取件。

在直接上游运行登记命令。省略 `--channels` 会允许下游同步上游拥有的所有渠道。

```sh
ha-cupbearer distribution admin node add --base-url "$PARENT_URL" \
  --admin-token "$PARENT_ADMIN_TOKEN" --name mirror-b --channels release
```

将返回的 `node_id` 和 `private_key` 分别填入 B 的凭据文件 `node_id` 和 `node_private_key`。`root_public_key` 填原站根公钥，整棵树使用同一个信任锚。如果 B 接受下游，再为 B 配置独立的 `admin_token`。该令牌用于 B 本地的 `admin node add`、`admin nodes` 和 `admin node rm --id NAME`。撤销只作用于登记所在的直接上游。

下面是 B 的节点配置。`public` 允许匿名用户读取 `release`，同步接口始终要求直接上游白名单中的节点签名。`sync_min_interval_seconds` 按下游身份限制元数据轮询，默认 `0`。超限返回 HTTP `429` 和 `Retry-After`。把子节点的 `sync_interval_seconds` 设置得至少与父节点的限频间隔一样长。

```yaml
node:
  role: mirror
  listen: 127.0.0.1:2780
  public: true
  data_dir: ./data/mirror-b
  limits:
    sync_min_interval_seconds: 20
mirror:
  upstream_base_url: https://mirror-a.example.org
  sync_interval_seconds: 60
  channels:
    release:
      policy: full
```

每个镜像使用独立数据目录，同步游标属于直接上游的日志。更换上游或扩大同步范围时，使用新的镜像数据目录重新拉取。各实例的上游配置应形成一棵无环树。

## Legacy 功能核对

| 能力 | 合并后的入口与验证 |
| --- | --- |
| 初始化、项目与镜像节点管理 | `distribution init`、`distribution admin`。新库初始化和进程内的项目、节点登记已验证。 |
| 内容寻址、渠道鉴权、签名发布、构建血缘 | 新 Grail 上传本机文件，可传构建器、提交和来源版本。运维可用 `distribution publish --manifest FILE` 提交已上传的摘要或 `external_url` 资源。发布、验签、下载、重试与版本冲突已通过进程内测试。外部 URL 的实际下载仍待联网验证。 |
| 版本解析、取件、撤销、宽限期 | `distribution resolve` 验证根密钥和版本签名。原站继续提供撤销、恢复、设置和取消宽限期。已测试撤销、恢复、宽限选择和引用保护。 |
| 镜像拉取和部署取件 | 已通过进程内测试验证三层镜像、同级分支、渠道授权、逐节点同步限频、签名验证、缺失字节重试、撤回和删除传播，以及 Cupbearer 部署组件从镜像验签并暂存产物。 |
| 实际进程和部署回滚 | 容器和独立监听器启动、Tinyvisor 重启及失败回滚、生产切换仍需在可监听 TCP 的环境验收。 |
