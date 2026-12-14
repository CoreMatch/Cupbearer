<div align="center">
  <h1>Armorial Cupbearer</h1>
  <p><strong>从暂存到健康检查，发布过程可控。</strong></p>
  <p><a href="./README.md">English</a></p>
</div>

Armorial Cupbearer 通过以裸金属为先的控制路径交付和部署 Armorial 服务。它整合产物暂存、软链激活、健康与冒烟检查、回滚，以及由它监督运行的 Cupbearer WebUI 运维界面。

## 为什么选择 Armorial Cupbearer

- **校验和暂存。** 基于校验和的暂存路径在激活前准备产物文件。
- **分发已签名的版本。** Grail 将本机编译的产物上传到 Cupbearer 原站。下级 Cupbearer 镜像可以继续分发，原站和镜像都能通过 Tinyvisor 部署服务。
- **激活并验证。** 软链切换后执行健康检查和可选冒烟检查，裸金属变更失败时可回滚。
- **为高风险操作设门。** 分级预检与凭据引用暴露阻断项，同时避免把秘密值写入清单。
- **初始化可续跑。** 可恢复的初始化流程和受监督的 Cupbearer WebUI 减少重复操作。
- **容器按摘要回滚。** 托管容器回滚锁定记录的镜像摘要，而非可移动的标签。

## 进一步了解

- [Docker Hub 上的 Armorial Cupbearer](https://hub.docker.com/r/limeight/ha-cupbearer) — 已发布容器镜像
- [GitHub 上的 Armorial Cupbearer](https://github.com/CoreMatch/Cupbearer) — 规范源码仓库
- [签名分发与本机 Docker 验收](design/grail-legacy-merge.md) — 原站和镜像配置、部署流程与实测结果
- [Armorial Cupbearer API 契约](https://github.com/CoreMatch/MC-Contract/blob/main/docs/api/openapi/ha-cupbearer.yaml) — 版本化交付接口
- [Cupbearer WebUI](https://github.com/CoreMatch/Cupbearer-WebUI) — 运维控制台

## 本地构建和测试

按 [go.mod](go.mod) 选择 Go 版本，在仓库根目录执行 `go test ./...` 和 `go build -o cupbearer .`。二进制读取工作目录的 `config.yaml`。需要隔离试跑时，可用[裸机配置示例](deploy/config/ha-cupbearer.baremetal.example.yaml)准备测试配置。

## 边界

签名分发与部署暂存会校验产物摘要。旧版 `/api/v1/artifacts` 接口直接提供本地文件。容器触发需要单独执行回滚。当前生产路径使用直接原子切换。

## 许可证

[AGPL-3.0](LICENSE)
