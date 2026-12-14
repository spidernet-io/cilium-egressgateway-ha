# 开发指南

本文介绍如何构建、测试和发布 cilium-egressgateway-ha。工作原理见[设计文档](design.md)。

## 1. 构建和单元测试

```bash
make generate   # 重新生成 deepcopy 和 CRD（charts/cilium-egressgateway-ha/crds）
make build
make test       # 单元测试；netops 的测试需要 root，在独立的 netns 中运行
make image      # 构建 controller 和 agent 镜像
make lint-license                    # 检查 Go 和 shell 文件的 license header（需要 docker）
make lint-license LICENSE_MODE=fix   # 为缺少 header 的文件补上
```

新增的 Go 和 shell 文件需要带上 license header，pull request 上会检查：

```go
// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0
```

## 2. E2E 测试

e2e 测试是 `test/e2e` 下的 [Ginkgo](https://onsi.github.io/ginkgo/) suite，每个目录对应一类场景：`crd`、`webhook`、`switchover`、`failover` 和 `reliability`。每个 pull request 都会在 GitHub Actions 中运行这些测试；在本地运行需要 docker、kind 和 helm：

```bash
make e2e          # 依次执行下面的所有步骤
make e2e-cluster  # 创建 kind 集群 "egw-e2e"（独立的 docker 网络、最新版 Cilium、client Pod 和外部服务）
make e2e-deploy   # 用当前代码构建镜像，加载到 kind 中并安装 chart
make e2e-install  # 用本地已有的镜像安装 chart，不重新构建
make e2e-test     # 用 ginkgo 运行测试，例如 E2E_LABEL='!disruptive'
make e2e-logs     # 收集日志到 .e2e/logs
make e2e-clean    # 删除集群
```

- 默认安装最新版本的 Cilium chart，可以用 `CILIUM_VERSION` 指定版本。
- `failover` 和 `reliability` 带有 `disruptive` label：它们会杀掉并重启节点容器、停止 kubelet、停止 API Server 约 1 分钟，并用 iptables 隔离节点。
- kind 可能需要在宿主机上设置 `fs.inotify.max_user_instances=512`。

更详细的步骤、变量和排错方法见[在本地运行 e2e 测试](e2e-test.md)。

## 3. 文档图片

`docs/images` 下的 `.drawio` 是源文件，`.png` 由它导出。README 使用产品架构图 `product-architecture`，设计文档使用其他的图。图中的文字统一用英文。导出命令（以 `architecture` 为例）：

```bash
docker run --rm --shm-size=1g -e DRAWIO_DESKTOP_COMMAND_TIMEOUT=60s \
  -v "$PWD/docs/images:/data" -w /data rlespinasse/drawio-desktop-headless \
  -x -f png -s 2 -b 20 -o architecture.png architecture.drawio
```

不加 `--shm-size` 时，较大的图在导出时会卡住直到超时。

## 4. 发布

推送 `vX.Y.Z` tag 会运行 [release.yaml](../.github/workflows/release.yaml)：

- `release-X.Y` 分支不存在时，从这个 tag 创建它。
- 推送多架构镜像 `ghcr.io/spidernet-io/cilium-egressgateway-ha/{controller,agent}:vX.Y.Z`。
- 推送 chart `oci://ghcr.io/spidernet-io/charts/cilium-egressgateway-ha`，版本为 `X.Y.Z`。
- 创建 GitHub release，release notes 根据合入的 pull request 生成。

`vX.Y.Z-rc.1` 这类 tag 会发布为 prerelease，不创建分支。

每个合入 `main` 的 commit 都会推送带 commit sha 和 `latest` tag 的多架构镜像。lint 和 e2e 测试只在 pull request 上运行。
