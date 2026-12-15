# cilium-egressgateway-ha

[![CI](https://github.com/spidernet-io/cilium-egressgateway-ha/actions/workflows/ci.yaml/badge.svg)](https://github.com/spidernet-io/cilium-egressgateway-ha/actions/workflows/ci.yaml)
[![Release](https://img.shields.io/github/v/release/spidernet-io/cilium-egressgateway-ha)](https://github.com/spidernet-io/cilium-egressgateway-ha/releases)

**English** | [**简体中文**](./README-zh_CN.md)

High availability for the Cilium community Egress Gateway.

## Introduction

The [Cilium Egress Gateway](https://docs.cilium.io/en/stable/network/egress-gateway/egress-gateway/)
sends the traffic of selected Pods to a gateway node, and SNATs it to a fixed egress IP. External
services, such as firewalls and databases, then see one stable source IP. But the community
edition has no gateway high availability:

- Cilium selects the gateway node by the policy's `nodeSelector` and does not check if the node is
  healthy. When the gateway node goes down, Cilium still selects it, and the egress traffic is lost.
- Cilium does not configure the egress IP. It only looks for an interface that already has the IP.
  If no interface has it, the traffic is dropped.
- When two nodes on the same layer 2 network hold the egress IP, reply packets can go to the wrong
  node, and all egress traffic fails.

cilium-egressgateway-ha fixes these problems without changes to Cilium. It keeps a group of egress
nodes, makes one of them the active gateway, puts the egress IP on that node only, and moves the
egress IP and the gateway to a standby node when the active node fails.

## Architecture

![architecture](docs/images/product-architecture.png)

- **controller**: a Deployment with 2 replicas, one of which is elected by a Lease. It probes the
  active gateway, selects a new one when the active gateway fails, moves the
  `egressgateway-ha.spidernet.io/active-node` label, and serves the admission webhooks.
- **agent**: a DaemonSet on the egress nodes. On the active gateway it adds the egress IPs to the
  interface and sends GARP. On the other nodes it makes sure that the egress IPs are not present.
- **`EgressGatewayHA`**: a cluster-scoped resource named `default`. It holds the egress nodes,
  the egress IPs, the current active node and the switch status.

Your `CiliumEgressGatewayPolicy` selects the gateway with the active node label, so Cilium always
uses the node that the controller selected. See the [design doc](docs/design.md) for how
failure detection and the switch work, and the [detailed architecture](docs/images/architecture.png).

## Core Features

- **Automatic failover**: the controller detects a down or unreachable gateway with TCP probes and
  the Node `Ready` condition. The egress IP moves to a healthy egress node, and egress traffic
  recovers in about 20 seconds.
- **The data plane does not depend on the control plane**: restarts and upgrades of the controller,
  the agent or cilium-agent, and API Server outages, do not cause a switch and do not stop egress
  traffic.
- **Only one node holds the egress IP**: a two-phase switch adds the egress IP on the new node first
  and moves the label after that. Duplicate address detection runs before the new node adds the IP.
- **Manual switch**: change `spec.activeNode` to move the gateway before node maintenance.
- **Policy webhook**: fills in a default egress IP for managed policies and rejects egress IPs out
  of the configured range.
- **Observability**: Prometheus metrics, Kubernetes Events and status conditions for each switch.
  See [Metrics](docs/metrics.md).

## Failover Behavior

| Event | Switch | Egress traffic |
|---|---|---|
| Active gateway down or unreachable | Yes | Stops for about 18 to 23 seconds |
| kubelet on the active gateway stopped for more than about 40 to 50 seconds | Yes (Node NotReady) | Existing connections are closed at the switch |
| kubelet restarts quickly | No | Not affected |
| agent, controller or cilium-agent restart or upgrade | No | Not affected |
| API Server unavailable | No | Not affected |
| Failed node recovers | No, it does not switch back | Not affected |
| Manual switch with `spec.activeNode` | Yes | Short stop, existing connections are closed |

Each event is tested by the e2e tests in a kind cluster. See the [design doc](docs/design.md#32-各种事件的结果)
for the full list.

## Quick Start

**Prerequisites**

- Kubernetes v1.30 or later.
- Cilium with egress gateway enabled (`egressGateway.enabled=true`, `bpf.masquerade=true`,
  `kubeProxyReplacement=true`).
- One or more free IPv4 addresses for egress, in the same layer 2 subnet as the egress nodes.
- At least 2 egress nodes. 3 are recommended for production.

**1. Label the egress nodes**

```bash
kubectl label node <node1> <node2> <node3> egressgateway-ha.spidernet.io/egress-node=true
```

**2. Install the chart**

```bash
helm install egwha oci://ghcr.io/spidernet-io/charts/cilium-egressgateway-ha -n kube-system \
  --set 'egressGatewayHA.egressIPs={192.168.10.100-192.168.10.110}' --wait
kubectl get egressgatewayha
```

**3. Create an egress policy**

Use the active node label as the `nodeSelector`. The webhook fills in the egress IP if you leave it
empty.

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
  - 192.168.20.0/24   # external services
  egressGateway:
    nodeSelector:
      matchLabels:
        egressgateway-ha.spidernet.io/active-node: "true"
```

Pods in the `app-a` namespace now reach `192.168.20.0/24` with the egress IP as the source IP.
See [Get started](docs/get-started.md) for the full steps, including verification, manual switch
and uninstall.

## Limitations

- Existing connections are closed at a switch, because the SNAT state on the old gateway is not
  moved. Applications must reconnect.
- Only IPv4 is supported.
- One active gateway at a time. There is no load balancing between gateways.
- The upstream switch or router must accept GARP.
- A switch cannot complete while the API Server is unavailable.

See the [design doc](docs/design.md#7-限制与风险) for all limitations and risks.

## Documentation

- [Get started](docs/get-started.md): install, create a managed policy, verify and switch.
- [Design](docs/design.md): how failure detection and the switch work.
- [Metrics](docs/metrics.md): controller and agent metrics, the Grafana dashboard, and alert rule examples.
- [Cilium behavior](docs/reference/cilium-behavior.md): the Cilium behavior that this project depends on.
- [Design details](docs/reference/design-details.md): CRD fields, probes, webhook, RBAC and design choices.
- [Development](docs/development.md): build, unit tests, e2e tests and release.

## Contributing

Issues and pull requests are welcome. See [Development](docs/development.md) to build the project
and run the tests.

## License

This project is licensed under the [Apache License 2.0](LICENSE).
