# cilium-egressgateway-ha

[![CI](https://github.com/spidernet-io/cilium-egressgateway-ha/actions/workflows/ci.yaml/badge.svg)](https://github.com/spidernet-io/cilium-egressgateway-ha/actions/workflows/ci.yaml)
[![Release](https://img.shields.io/github/v/release/spidernet-io/cilium-egressgateway-ha)](https://github.com/spidernet-io/cilium-egressgateway-ha/releases)

[**English**](./README.md) | **简体中文**

为 Cilium 社区版 Egress Gateway 提供高可用。

## 简介

[Cilium Egress Gateway](https://docs.cilium.io/en/stable/network/egress-gateway/egress-gateway/)
可以把匹配的 Pod 流量转发到网关节点，并 SNAT 成固定的出口 IP。集群外的防火墙、数据库等服务因此看到一个稳定的源 IP。但社区版**不提供网关高可用**：

- Cilium 按 policy 的 `nodeSelector` 选择网关节点，不检查节点是否健康。网关节点宕机后，Cilium 仍然选择它，出口流量黑洞。
- Cilium 不配置出口 IP，只在网关节点上查找哪块网卡拥有这个 IP，找不到就丢弃流量。
- 同一个二层网络中，如果多个节点同时持有出口 IP，回包可能被送到错误的节点，流量全部失败。

cilium-egressgateway-ha 在不修改 Cilium 的前提下解决这些问题：它管理一组出口节点，从中选出一个主网关，只在主网关上配置出口 IP；主网关故障时，把出口 IP 和网关一起切换到备节点。

## 架构

![整体架构](docs/images/product-architecture.png)

- **controller**：Deployment，2 个副本，用 Lease 选出一个工作实例。负责探测主网关、主网关故障时选出新的主网关、移动 `egressgateway-ha.spidernet.io/active-node` label，并提供 admission webhook。
- **agent**：DaemonSet，运行在出口节点上。本节点是主网关时，把出口 IP 配到网卡上并发送 GARP；不是主网关时，确保网卡上没有出口 IP。
- **`EgressGatewayHA`**：集群级资源，名字固定为 `default`。记录出口节点、出口 IP、当前主网关和切换状态。

用户的 `CiliumEgressGatewayPolicy` 用主网关 label 选择网关，所以 Cilium 使用的网关始终是 controller 选出的节点。故障检测和切换的原理见[设计文档](docs/design.md)和[详细架构图](docs/images/architecture.png)。

## 核心功能

- **自动故障切换**：controller 通过 TCP 探测和 Node 的 `Ready` condition 发现主网关宕机或不可达，把出口 IP 切换到健康的出口节点，出口流量约 20 秒内恢复。
- **控制面问题不影响数据面**：controller、agent、cilium-agent 重启或升级，以及 API Server 不可用，都不会触发切换，也不会中断出口流量。
- **任何时刻只有一个节点持有出口 IP**：两阶段切换，先在新节点上配好出口 IP，再移动 label；新节点添加出口 IP 前先做重复地址检测。
- **手动切换**：修改 `spec.activeNode`，在节点维护前把主网关切走。
- **Policy webhook**：为被管理的 policy 补全默认出口 IP，并拒绝不在配置范围内的出口 IP。
- **可观测性**：提供 Prometheus metrics、Kubernetes Event 和 status conditions，记录每一次切换。见 [Metrics](docs/metrics.md)。

## 故障切换行为

| 事件 | 是否切换 | 出口流量 |
|---|---|---|
| 主网关宕机或网络不可达 | 是 | 中断约 18～23 秒 |
| 主网关 kubelet 停止超过约 40～50 秒 | 是（Node NotReady） | 切换时已有连接断开 |
| kubelet 短暂重启 | 否 | 不受影响 |
| agent、controller、cilium-agent 重启或升级 | 否 | 不受影响 |
| API Server 不可用 | 否 | 不受影响 |
| 故障节点恢复 | 否，不切回 | 不受影响 |
| 修改 `spec.activeNode` 手动切换 | 是 | 短暂中断，已有连接断开 |

以上每一项都在 kind 集群中用 e2e 测试验证过。完整列表见[设计文档](docs/design.md#32-各种事件的结果)。

## 快速开始

**前提条件**

- Kubernetes v1.30 或更高版本。
- 已安装 Cilium 并开启 egress gateway（`egressGateway.enabled=true`、`bpf.masquerade=true`、`kubeProxyReplacement=true`）。
- 一个或一段空闲的 IPv4 地址作为出口 IP，和出口节点的网卡在同一个二层网段。
- 至少 2 个出口节点，生产环境建议 3 个。

**1. 给出口节点打 label**

```bash
kubectl label node <node1> <node2> <node3> egressgateway-ha.spidernet.io/egress-node=true
```

**2. 安装 chart**

```bash
helm install egwha oci://ghcr.io/spidernet-io/charts/cilium-egressgateway-ha -n kube-system \
  --set 'egressGatewayHA.egressIPs={192.168.10.100-192.168.10.110}' --wait
kubectl get egressgatewayha
```

**3. 创建 egress policy**

`nodeSelector` 写成主网关 label。egressIP 可以不填，webhook 会自动补全。

```yaml
apiVersion: cilium.io/v2
kind: CiliumEgressGatewayPolicy
metadata:
  name: egress-app-a
spec:
  selectors:
  - podSelector:
      matchLabels:
        io.kubernetes.pod.namespace: app-a
  destinationCIDRs:
  - 192.168.20.0/24   # 集群外的服务
  egressGateway:
    nodeSelector:
      matchLabels:
        egressgateway-ha.spidernet.io/active-node: "true"
```

此后 `app-a` 命名空间中的 Pod 访问 `192.168.20.0/24` 时，源 IP 就是出口 IP。验证、手动切换和卸载等完整步骤见[快速开始](docs/get-started.md)。

## 限制

- 切换时已有连接会断开：旧网关上的 SNAT 状态不会迁移，应用需要重新建立连接。
- 只支持 IPv4。
- 同一时刻只有一个主网关，不做多网关负载均衡。
- 上游交换机或路由器必须接受 GARP。
- API Server 不可用时无法完成切换。

全部限制与风险见[设计文档](docs/design.md#7-限制与风险)。

## 文档

- [快速开始](docs/get-started.md)：安装、创建被管理的 policy、验证和主备切换。
- [设计文档](docs/design.md)：故障检测和切换的原理。
- [Metrics](docs/metrics.md)：controller 和 agent 的 metrics、Grafana 面板，以及告警规则示例。
- [Cilium Egress Gateway 行为分析](docs/reference/cilium-behavior.md)：本项目依赖的 Cilium 行为。
- [设计细节](docs/reference/design-details.md)：CRD 字段、探测、webhook、RBAC 和方案选择。
- [开发指南](docs/development.md)：构建、单元测试、e2e 测试和发布。

## 参与贡献

欢迎提交 issue 和 pull request。构建项目和运行测试的方法见[开发指南](docs/development.md)。

## 许可证

本项目基于 [Apache License 2.0](LICENSE) 开源。
