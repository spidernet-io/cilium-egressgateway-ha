// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0

// Package metrics defines the Prometheus metrics of the controller and the
// agent. They are registered in the controller-runtime registry and served on
// the manager metrics endpoint.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const namespace = "egressgateway_ha"

// Controller metrics. Only the elected replica updates them.
var (
	SwitchesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "switches_total",
		Help: "Started switches of the active node, by reason (Initial, Failover, Manual, EgressNodeRemoved).",
	}, []string{"reason"})

	SwitchDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: "switch_duration_seconds",
		Help:    "Time from the start of a switch to its completion, by reason.",
		Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300},
	}, []string{"reason"})

	// A vector without labels, so that the metric is absent instead of 0 until
	// the first switch completes. Set it with WithLabelValues().
	LastSwitchTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "last_switch_timestamp_seconds",
		Help: "Unix time when the last switch completed. Absent until a switch completes after the controller starts.",
	}, nil)

	ActiveNode = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "active_node",
		Help: "1 for the node in spec.activeNode.",
	}, []string{"node"})

	Condition = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "condition",
		Help: "1 for the current status and reason of each EgressGatewayHA condition.",
	}, []string{"type", "status", "reason"})

	EgressNodeReachable = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "egress_node_reachable",
		Help: "1 when the last TCP probe of the egress node succeeded.",
	}, []string{"node"})

	EgressNodeProbeConsecutiveFailures = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "egress_node_probe_consecutive_failures",
		Help: "Consecutive failed TCP probes of the egress node. The node fails when it reaches the failure threshold.",
	}, []string{"node"})

	EgressNodeProbeDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: "egress_node_probe_duration_seconds",
		Help:    "Duration of successful TCP probes of the egress node.",
		Buckets: prometheus.ExponentialBuckets(0.0005, 2, 13),
	}, []string{"node"})

	EgressNodeAvailable = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "egress_node_available",
		Help: "1 when the egress node can become the active node.",
	}, []string{"node"})

	ActiveNodeComponentReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "active_node_component_ready",
		Help: "1 when the component (agent, cilium-agent) on the active node is ready. Never triggers a switch.",
	}, []string{"component"})
)

// Agent metrics.
var (
	AgentEgressIP = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace, Name: "agent_egress_ip",
		Help: "1 for each managed egress IP configured on the local node.",
	}, []string{"interface", "ip"})

	AgentConflictsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "agent_dad_conflicts_total",
		Help: "Duplicate address detections that found another device answering for the egress IP.",
	}, []string{"ip"})

	AgentIPOperationErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "agent_ip_operation_errors_total",
		Help: "Failed egress IP operations on the local node, by operation (add, del, detect).",
	}, []string{"op"})

	AgentGARPFailuresTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Name: "agent_garp_failures_total",
		Help: "Gratuitous ARP announcements of egress IPs that failed to send.",
	})
)

// Operations of AgentIPOperationErrorsTotal.
const (
	OpAdd    = "add"
	OpDel    = "del"
	OpDetect = "detect"
)

func RegisterController() {
	ctrlmetrics.Registry.MustRegister(SwitchesTotal, SwitchDuration, LastSwitchTimestamp, ActiveNode, Condition,
		EgressNodeReachable, EgressNodeProbeConsecutiveFailures, EgressNodeProbeDuration,
		EgressNodeAvailable, ActiveNodeComponentReady)
}

func RegisterAgent() {
	ctrlmetrics.Registry.MustRegister(AgentEgressIP, AgentConflictsTotal, AgentIPOperationErrorsTotal, AgentGARPFailuresTotal)
}

func Bool(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
