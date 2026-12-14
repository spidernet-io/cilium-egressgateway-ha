# Metrics

controller 和 agent 都提供 Prometheus metrics，名字都以 `egressgateway_ha_` 开头。本文列出每个 metric 的含义和用法，并给出常用的告警规则。

## 1. 采集方式

| 组件 | 端口 | Service | 说明 |
|---|---|---|---|
| controller | `controller.metricsPort`，默认 8080 | `egwha-controller-metrics`（headless） | 只有拿到 Lease 的工作实例会更新 metrics，另一个副本没有这些数据 |
| agent | `agent.metricsPort`，默认 9791 | `egwha-agent-metrics`（headless） | agent 使用 host 网络，端口在节点上监听；每个出口节点一个 agent |

安装了 Prometheus Operator 时，可以让 chart 创建 ServiceMonitor：

```yaml
serviceMonitor:
  enabled: true
  interval: 30s
  labels: {}        # 按 Prometheus 的 serviceMonitorSelector 填写
```

agent 的 ServiceMonitor 会把 Pod 所在节点写到 `node` label 上，用来区分出口 IP 在哪个节点。

DaoCloud Insight 只采集带 `operator.insight.io/managed-by: insight` label 的 ServiceMonitor：

```yaml
serviceMonitor:
  enabled: true
  labels:
    operator.insight.io/managed-by: insight
```

手动查看：

```console
$ kubectl -n kube-system get lease egressgateway-ha-controller -o jsonpath='{.spec.holderIdentity}'
egwha-controller-7cd84d567f-92dsb_...
$ kubectl get --raw "/api/v1/namespaces/kube-system/pods/egwha-controller-7cd84d567f-92dsb:8080/proxy/metrics" | grep ^egressgateway_ha
egressgateway_ha_active_node{node="egw-e2e-worker"} 1
egressgateway_ha_active_node_component_ready{component="agent"} 1
egressgateway_ha_active_node_component_ready{component="cilium-agent"} 1
egressgateway_ha_condition{reason="AsExpected",status="True",type="Ready"} 1
egressgateway_ha_condition{reason="Completed",status="False",type="Switching"} 1
egressgateway_ha_condition{reason="EgressIPsConfigured",status="True",type="GatewayReady"} 1
egressgateway_ha_condition{reason="Initial",status="True",type="ActiveNodeElected"} 1
egressgateway_ha_condition{reason="KubeletReady",status="True",type="ActiveNodeReady"} 1
egressgateway_ha_condition{reason="ProbeSucceeded",status="True",type="ActiveNodeReachable"} 1
egressgateway_ha_egress_node_available{node="egw-e2e-worker"} 1
egressgateway_ha_egress_node_available{node="egw-e2e-worker2"} 1
egressgateway_ha_egress_node_reachable{node="egw-e2e-worker"} 1
egressgateway_ha_egress_node_reachable{node="egw-e2e-worker2"} 1

# 在主网关节点上执行
$ curl -s localhost:9791/metrics | grep ^egressgateway_ha
egressgateway_ha_agent_egress_ip{interface="eth0",ip="172.21.255.195"} 1
```

counter 和 histogram 类型的 metric（`switches_total`、`switch_duration_seconds`、`egress_node_probe_duration_seconds`、`agent_*_total`）在第一次计数之前不会出现，上面的输出中就没有它们；`last_switch_timestamp_seconds` 在 controller 启动后第一次切换完成之前也不会出现。进程重启后 counter 从 0 开始，查询时请用 `increase()` 或 `rate()`。

## 2. controller metrics

| metric | 类型 | label | 含义 |
|---|---|---|---|
| `egressgateway_ha_active_node` | gauge | `node` | 当前主网关（`spec.activeNode`）为 1。没有主网关时没有数据 |
| `egressgateway_ha_switches_total` | counter | `reason` | 开始的切换次数。reason 为 `Initial`（初次选主）、`Failover`（故障切换）、`Manual`（手动切换）、`EgressNodeRemoved`（主网关不再是出口节点） |
| `egressgateway_ha_switch_duration_seconds` | histogram | `reason` | 从开始切换（`SwitchStarted`）到切换完成（`SwitchCompleted`）的耗时，包括等待新主网关配置出口 IP 和迁移 active label。开始时间记录在 switch annotation 中，controller 重启或换主后仍能算出耗时。不包括发现故障所用的时间（探测间隔 × 失败阈值） |
| `egressgateway_ha_last_switch_timestamp_seconds` | gauge | 无 | 最近一次切换完成的 Unix 时间（秒）。controller 启动后第一次切换完成之前没有数据 |
| `egressgateway_ha_condition` | gauge | `type`、`status`、`reason` | `EgressGatewayHA` 每个 condition 当前的 status 和 reason 为 1，每个 type 只有一条数据。和 `kubectl get egressgatewayha default -o yaml` 中的 conditions 一致 |
| `egressgateway_ha_egress_node_reachable` | gauge | `node` | 出口节点最近一次 TCP 探测成功为 1，失败为 0。关闭 `controller.egressNodeProbe.enabled` 时没有数据 |
| `egressgateway_ha_egress_node_probe_consecutive_failures` | gauge | `node` | 出口节点 TCP 探测连续失败的次数，探测成功后归零。达到 `controller.egressNodeProbe.failureThreshold` 时节点被判定为故障，可以用它观察节点离阈值还差多少。关闭探测时没有数据 |
| `egressgateway_ha_egress_node_probe_duration_seconds` | histogram | `node` | 出口节点成功的 TCP 探测耗时，用于判断 controller 到出口节点的网络质量。失败的探测不计入。关闭探测时没有数据 |
| `egressgateway_ha_egress_node_available` | gauge | `node` | 出口节点可以成为主网关为 1。需要同时满足：TCP 探测成功、Node Ready、有 CiliumNode、cilium-agent Ready（`controller.ciliumAgentCheck.enabled` 时）、agent Pod Ready |
| `egressgateway_ha_active_node_component_ready` | gauge | `component` | 主网关上的组件就绪为 1。component 为 `agent` 和 `cilium-agent`（`controller.ciliumAgentCheck.enabled` 时）。组件未就绪不会触发切换，只用于告警 |

`condition` 的常见取值：

| type | 正常 | 需要关注 |
|---|---|---|
| `Ready` | `True/AsExpected` | `False`，reason 为第一个异常的 condition type |
| `Switching` | `False/Completed` | `True/NoAvailableEgressNode`：主网关故障但没有可切换的节点；`True/EgressIPConflict`：新主网关上的出口 IP 被其他设备占用；`True/WaitingForGateway` 长时间不结束 |
| `ActiveNodeReachable` | `True/ProbeSucceeded` | `False/ProbeFailed` |
| `ActiveNodeReady` | `True/KubeletReady` | `False` 或 `Unknown` |
| `GatewayReady` | `True/EgressIPsConfigured` 或 `True/NoManagedPolicy` | `False/EgressIPConflict`、`False/InterfaceNotFound`、`False/ConfigureFailed` |

## 3. agent metrics

| metric | 类型 | label | 含义 |
|---|---|---|---|
| `egressgateway_ha_agent_egress_ip` | gauge | `interface`、`ip` | 本节点网卡上由本项目管理的出口 IP，每个 IP 一条，值为 1。正常情况下只有主网关有数据 |
| `egressgateway_ha_agent_dad_conflicts_total` | counter | `ip` | 添加出口 IP 前做重复地址检测，发现其他设备已经在使用这个 IP 的次数 |
| `egressgateway_ha_agent_ip_operation_errors_total` | counter | `op` | 出口 IP 操作失败的次数。op 为 `add`（添加到网卡）、`del`（从网卡删除）、`detect`（重复地址检测本身出错，不包括发现冲突） |
| `egressgateway_ha_agent_garp_failures_total` | counter | 无 | 免费 ARP（GARP）发送失败的次数，包括添加出口 IP 后的通告和周期性通告。发送失败时上游设备可能仍把出口 IP 指向旧节点 |

## 4. controller-runtime 自带的 metrics

controller 和 agent 基于 controller-runtime，同一个端口上还有它自带的 metrics，常用的有：

| metric | 含义 |
|---|---|
| `controller_runtime_reconcile_total{controller,result}` | reconcile 次数，result 为 `success`、`error`、`requeue`、`requeue_after` |
| `controller_runtime_reconcile_errors_total{controller}` | reconcile 返回错误的次数，例如访问 API server 失败、配置出口 IP 失败 |
| `controller_runtime_reconcile_time_seconds{controller}` | reconcile 耗时 |
| `workqueue_depth{name}` | 工作队列中等待处理的数量 |
| `leader_election_master_status{name}` | controller 当前实例是否持有 Lease，1 表示工作实例 |
| `rest_client_requests_total{code,method,host}` | 访问 API server 的请求数，按返回码统计 |

此外还有 Go 运行时和进程的 metrics（`go_*`、`process_*`）。

## 5. Grafana 面板

chart 自带面板 [`charts/cilium-egressgateway-ha/dashboards/egressgateway-ha.json`](../charts/cilium-egressgateway-ha/dashboards/egressgateway-ha.json)，包括：

- Overview：当前主网关；Ready 状态，不正常时显示第一个异常的 condition；可用出口节点数；主网关上 agent 和 cilium-agent 是否就绪；所选时间范围内的切换次数、平均切换耗时和距上次切换的时间；agent 异常（重复出口 IP、DAD 冲突、出口 IP 操作失败、GARP 发送失败）；
- Egress nodes：每个出口节点的角色、是否可用、TCP 探测结果、连续失败次数、探测耗时 p99 和出口 IP 数；TCP 探测耗时（p50、p99）和连续失败次数的趋势；各节点角色和可用性的历史，可以看出切换发生的时间；
- Switches and egress IPs：按 reason 的切换次数、各出口 IP 所在的节点和网卡、agent 异常的趋势。

可以在 Grafana 中手动导入这个 JSON，导入后在 `Data source` 变量中选择 Prometheus 数据源。安装了 Grafana Operator 时，可以让 chart 创建 `GrafanaDashboard`：

```yaml
grafanaDashboard:
  enabled: true
  namespace: ""                    # 默认为 release 所在的命名空间
  labels: {}
  instanceSelector:                # 选择要导入面板的 Grafana 实例，必填
    matchLabels:
      dashboards: grafana
  allowCrossNamespaceImport: false # 面板和 Grafana 实例不在同一个命名空间时设为 true
  folder: ""
```

DaoCloud Insight 的配置：

```yaml
grafanaDashboard:
  enabled: true
  labels:
    operator.insight.io/managed-by: insight
  instanceSelector:
    matchLabels:
      operator.insight.io/managed-by: insight
  allowCrossNamespaceImport: true
```

## 6. 告警规则示例

```yaml
groups:
- name: egressgateway-ha
  rules:
  # 汇总状态异常，例如主网关不可达、出口 IP 未配置、没有可用节点
  - alert: EgressGatewayHANotReady
    expr: egressgateway_ha_condition{type="Ready",status="False"} == 1
    for: 1m
    annotations:
      summary: "EgressGatewayHA is not ready: {{ $labels.reason }}"

  # 主网关故障，但没有可以切换的出口节点
  - alert: EgressGatewayHANoAvailableEgressNode
    expr: egressgateway_ha_condition{type="Switching",reason="NoAvailableEgressNode"} == 1
    annotations:
      summary: "No available egress node to switch to"

  # 发生了故障切换
  - alert: EgressGatewayHAFailover
    expr: increase(egressgateway_ha_switches_total{reason="Failover"}[10m]) > 0
    annotations:
      summary: "The active node failed over"

  # 可用的出口节点少于 2 个，主网关再故障时无法切换
  - alert: EgressGatewayHALowRedundancy
    expr: sum(egressgateway_ha_egress_node_available) < 2
    for: 5m
    annotations:
      summary: "Less than 2 available egress nodes"

  # 同一个出口 IP 出现在多个节点上（例如旧主网关失联后仍持有 IP）
  - alert: EgressGatewayHADuplicateEgressIP
    expr: count by (ip) (egressgateway_ha_agent_egress_ip) > 1
    for: 1m
    annotations:
      summary: "Egress IP {{ $labels.ip }} is configured on more than one node"

  # 主网关上的 agent 或 cilium-agent 长时间未就绪，不影响当前流量，但影响后续配置
  - alert: EgressGatewayHAActiveNodeComponentNotReady
    expr: egressgateway_ha_active_node_component_ready == 0
    for: 5m
    annotations:
      summary: "{{ $labels.component }} on the active node is not ready"

  # 切换耗时过长，阈值按实际环境调整
  - alert: EgressGatewayHASlowSwitch
    expr: |
      histogram_quantile(0.9, sum by (le) (rate(egressgateway_ha_switch_duration_seconds_bucket[1h]))) > 30
    annotations:
      summary: "90% of switches in the last hour took more than 30s"

  # 出口节点探测开始失败，但还没达到失败阈值
  - alert: EgressGatewayHAEgressNodeProbeFailing
    expr: egressgateway_ha_egress_node_probe_consecutive_failures > 0
    for: 2m
    annotations:
      summary: "TCP probes to egress node {{ $labels.node }} keep failing"

  # agent 增删出口 IP 失败
  - alert: EgressGatewayHAAgentIPOperationErrors
    expr: increase(egressgateway_ha_agent_ip_operation_errors_total[10m]) > 0
    annotations:
      summary: "Egress IP {{ $labels.op }} operations failed on {{ $labels.instance }}"

  # agent 发送免费 ARP 失败，上游设备可能仍把出口 IP 指向旧节点
  - alert: EgressGatewayHAAgentGARPFailures
    expr: increase(egressgateway_ha_agent_garp_failures_total[10m]) > 0
    annotations:
      summary: "Gratuitous ARP failed on {{ $labels.instance }}"

  # controller 或 agent 的 reconcile 持续出错，例如访问 API server 失败。
  # job 为 metrics Service 的名字，前缀随 release 名变化
  - alert: EgressGatewayHAReconcileErrors
    expr: |
      rate(controller_runtime_reconcile_errors_total{job=~"egwha-(controller|agent)-metrics"}[5m]) > 0
    for: 10m
    annotations:
      summary: "{{ $labels.job }} reconcile keeps failing"
```

切换的历史还可以通过 Event 查看：`kubectl get events --field-selector involvedObject.kind=EgressGatewayHA`。Event 默认保留 1 小时，controller 日志中也有对应的 INFO 记录。
