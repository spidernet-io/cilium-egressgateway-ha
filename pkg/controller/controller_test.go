// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	slimv1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/meta/v1"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/spidernet-io/cilium-egressgateway-ha/api/v1alpha1"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/k8s"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/metrics"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/probe"
)

// A non-default active label checks that the configured label is used everywhere.
var activeLabel = k8s.ActiveLabel{Key: "example.com/active", Value: "yes"}

const (
	ciliumNS = "kube-system"
	agentNS  = "egw"
)

type fakeStatus struct {
	c       client.Client
	applies int
}

func (s *fakeStatus) Apply(ctx context.Context, conds []metav1.Condition, nodes []v1alpha1.EgressNodeStatus) error {
	s.applies++
	egw := &v1alpha1.EgressGatewayHA{}
	if err := s.c.Get(ctx, client.ObjectKey{Name: v1alpha1.SingletonName}, egw); err != nil {
		return err
	}
	for _, t := range ownedConditions {
		meta.RemoveStatusCondition(&egw.Status.Conditions, t)
	}
	egw.Status.Conditions = append(egw.Status.Conditions, conds...)
	egw.Status.EgressNodes = nodes
	return s.c.Status().Update(ctx, egw)
}

type testNode struct {
	name        string
	egressNode  bool
	ready       bool
	ciliumReady bool
	agentReady  bool
}

func healthy(name string) testNode { return testNode{name, true, true, true, true} }

func objects(nodes ...testNode) []client.Object {
	var objs []client.Object
	cond := func(ok bool) corev1.ConditionStatus {
		if ok {
			return corev1.ConditionTrue
		}
		return corev1.ConditionFalse
	}
	for i, n := range nodes {
		l := map[string]string{}
		if n.egressNode {
			l["egress"] = "true"
		}
		reason := "KubeletReady"
		if !n.ready {
			reason = "NodeStatusUnknown"
		}
		objs = append(objs,
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.name, Labels: l}, Status: corev1.NodeStatus{
				Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", i+1)}},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: cond(n.ready), Reason: reason}}}},
			&ciliumv2.CiliumNode{ObjectMeta: metav1.ObjectMeta{Name: n.name}},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cilium-" + n.name, Namespace: ciliumNS, Labels: map[string]string{"k8s-app": "cilium"}},
				Spec: corev1.PodSpec{NodeName: n.name}, Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: cond(n.ciliumReady)}}}},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "agent-" + n.name, Namespace: agentNS, Labels: map[string]string{"app": "agent"}},
				Spec: corev1.PodSpec{NodeName: n.name}, Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: cond(n.agentReady)}}}},
		)
	}
	return objs
}

func newEGWHA(active string) *v1alpha1.EgressGatewayHA {
	return &v1alpha1.EgressGatewayHA{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.SingletonName, Generation: 1},
		Spec: v1alpha1.EgressGatewayHASpec{
			EgressNodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"egress": "true"}},
			Interface:          "eth0",
			EgressIPs:          []string{"10.0.0.100"},
			ActiveNode:         active,
		},
	}
}

type env struct {
	t        *testing.T
	c        client.Client
	r        *Reconciler
	status   *fakeStatus
	recorder *events.FakeRecorder
	// logs collects log lines when set.
	logs *[]string
}

func newEnv(t *testing.T, egw *v1alpha1.EgressGatewayHA, nodes ...testNode) *env {
	t.Helper()
	objs := objects(nodes...)
	if egw != nil {
		objs = append(objs, egw)
	}
	c := fake.NewClientBuilder().WithScheme(k8s.NewScheme()).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.EgressGatewayHA{}).Build()
	e := &env{t: t, c: c, status: &fakeStatus{c: c}, recorder: events.NewFakeRecorder(100)}
	e.r = &Reconciler{Client: c, Status: e.status, Recorder: e.recorder, Now: func() time.Time { return time.Unix(1_700_000_000, 0) },
		Config: Config{
			ActiveLabel:      activeLabel,
			CiliumAgentCheck: true, CiliumNamespace: ciliumNS, CiliumSelector: labels.SelectorFromSet(labels.Set{"k8s-app": "cilium"}),
			AgentNamespace: agentNS, AgentSelector: labels.SelectorFromSet(labels.Set{"app": "agent"}),
			ResyncInterval: 10 * time.Second,
		}}
	return e
}

func (e *env) reconcile() {
	e.t.Helper()
	ctx := context.Background()
	if e.logs != nil {
		ctx = logr.NewContext(ctx, funcr.New(func(prefix, args string) {
			*e.logs = append(*e.logs, args)
		}, funcr.Options{Verbosity: 1, LogInfoLevel: ptr.To("v")}))
	}
	res, err := e.r.Reconcile(ctx, reconcile.Request{})
	if err != nil {
		e.t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 10*time.Second {
		e.t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
}

func (e *env) egw() *v1alpha1.EgressGatewayHA {
	e.t.Helper()
	egw := &v1alpha1.EgressGatewayHA{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.SingletonName}, egw); err != nil {
		e.t.Fatal(err)
	}
	return egw
}

// histogram returns the sample count and sum of a histogram series.
func histogram(t *testing.T, o prometheus.Observer) (uint64, float64) {
	t.Helper()
	m := &dto.Metric{}
	if err := o.(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

func (e *env) switchRecord() *switchRecord {
	v, ok := e.egw().Annotations[SwitchAnnotation]
	if !ok {
		return nil
	}
	sw := &switchRecord{}
	if err := json.Unmarshal([]byte(v), sw); err != nil {
		e.t.Fatal(err)
	}
	return sw
}

// agentReports plays the agent on node: it writes status.activeNode and GatewayReady.
func (e *env) agentReports(node string, ready bool, reason, msg string) {
	e.t.Helper()
	egw := e.egw()
	egw.Status.ActiveNode = &v1alpha1.ActiveNodeStatus{Name: node, Ready: ready, EgressIPs: []string{"10.0.0.100"}}
	status := metav1.ConditionTrue
	if !ready {
		status = metav1.ConditionFalse
	}
	meta.SetStatusCondition(&egw.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionGatewayReady, Status: status, Reason: reason, Message: msg})
	if err := e.c.Status().Update(context.Background(), egw); err != nil {
		e.t.Fatal(err)
	}
}

// labelled returns the nodes with the active label as "name" when both Node
// and CiliumNode have it, or "name(Node)" / "name(CiliumNode)" when only one does.
func (e *env) labelled() string {
	e.t.Helper()
	ctx := context.Background()
	nodes, cns := &corev1.NodeList{}, &ciliumv2.CiliumNodeList{}
	if err := e.c.List(ctx, nodes); err != nil {
		e.t.Fatal(err)
	}
	if err := e.c.List(ctx, cns); err != nil {
		e.t.Fatal(err)
	}
	onCN := map[string]bool{}
	for _, cn := range cns.Items {
		onCN[cn.Name] = activeLabel.Matches(cn.Labels)
	}
	var out []string
	for _, n := range nodes.Items {
		switch on := activeLabel.Matches(n.Labels); {
		case on && onCN[n.Name]:
			out = append(out, n.Name)
		case on:
			out = append(out, n.Name+"(Node)")
		case onCN[n.Name]:
			out = append(out, n.Name+"(CiliumNode)")
		}
	}
	return strings.Join(out, ",")
}

func (e *env) setLabel(obj client.Object, on bool) {
	e.t.Helper()
	if err := e.c.Patch(context.Background(), obj, labelPatch(activeLabel, on)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) labelNode(name string) {
	e.setLabel(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, true)
	e.setLabel(&ciliumv2.CiliumNode{ObjectMeta: metav1.ObjectMeta{Name: name}}, true)
}

func (e *env) setNodeReady(name string, ready bool) {
	e.t.Helper()
	n := &corev1.Node{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: name}, n); err != nil {
		e.t.Fatal(err)
	}
	n.Status.Conditions[0].Status = corev1.ConditionFalse
	n.Status.Conditions[0].Reason = "NodeStatusUnknown"
	n.Status.Conditions[0].Message = "Kubelet stopped posting node status."
	if ready {
		n.Status.Conditions[0].Status = corev1.ConditionTrue
		n.Status.Conditions[0].Reason = "KubeletReady"
	}
	if err := e.c.Status().Update(context.Background(), n); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) setPodReady(ns, name string, ready bool) {
	e.t.Helper()
	p := &corev1.Pod{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, p); err != nil {
		e.t.Fatal(err)
	}
	p.Status.Conditions[0].Status = corev1.ConditionFalse
	if ready {
		p.Status.Conditions[0].Status = corev1.ConditionTrue
	}
	if err := e.c.Status().Update(context.Background(), p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) cond(t string) metav1.Condition {
	e.t.Helper()
	c := meta.FindStatusCondition(e.egw().Status.Conditions, t)
	if c == nil {
		e.t.Fatalf("condition %s not found", t)
	}
	return *c
}

func (e *env) expectCond(t string, status metav1.ConditionStatus, reason, msgSubstr string) {
	e.t.Helper()
	c := e.cond(t)
	if c.Status != status || c.Reason != reason || !strings.Contains(c.Message, msgSubstr) {
		e.t.Fatalf("%s = %s/%s %q, want %s/%s containing %q", t, c.Status, c.Reason, c.Message, status, reason, msgSubstr)
	}
}

func (e *env) expect(active, labelled string) {
	e.t.Helper()
	if got := e.egw().Spec.ActiveNode; got != active {
		e.t.Fatalf("spec.activeNode = %q, want %q", got, active)
	}
	if got := e.labelled(); got != labelled {
		e.t.Fatalf("labelled = %q, want %q", got, labelled)
	}
}

func (e *env) events() string {
	var out []string
	for {
		select {
		case ev := <-e.recorder.Events:
			out = append(out, ev)
		default:
			return strings.Join(out, "\n")
		}
	}
}

// steadyEnv returns an environment where active already has the label and is ready.
func steadyEnv(t *testing.T, active string, nodes ...testNode) *env {
	e := newEnv(t, newEGWHA(active), nodes...)
	e.labelNode(active)
	e.agentReports(active, true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	e.reconcile()
	e.expect(active, active)
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonAsExpected, "")
	e.events()
	return e
}

func TestReadyWithoutManagedPolicy(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	e.agentReports("n1", true, v1alpha1.ReasonNoManagedPolicy, "nothing to configure")
	e.reconcile()
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonAsExpected,
		"n1 is the active node; no managed CiliumEgressGatewayPolicy uses an egress IP yet")
}

func TestNext(t *testing.T) {
	s := newSnapshot(labels.Everything(), activeLabel, nil, nil, nil, nil)
	for _, n := range []string{"n1", "n2", "n3", "n4"} {
		s.nodes[n] = &nodeInfo{name: n, exists: true, egressNode: true, ready: true, hasCiliumNode: true, ciliumReady: true, agentReady: true}
	}
	s.nodes["n4"].agentReady = false
	for cur, want := range map[string]string{"": "n1", "n1": "n2", "n2": "n3", "n3": "n1", "n4": "n1", "n0": "n1", "n9": "n1"} {
		if got := s.next(cur); got != want {
			t.Errorf("next(%q) = %q, want %q", cur, got, want)
		}
	}
	s.nodes["n1"].ready, s.nodes["n3"].ready = false, false
	if got := s.next("n2"); got != "" {
		t.Errorf("next(n2) with no other available node = %q", got)
	}
}

func TestInitialElection(t *testing.T) {
	// n1 sorts first but its agent is not ready, n4 is not an egress node.
	e := newEnv(t, newEGWHA(""), testNode{"n1", true, true, true, false}, healthy("n3"), healthy("n2"),
		testNode{"n4", false, true, true, true})

	e.reconcile()
	e.expect("n2", "")
	if sw := e.switchRecord(); sw == nil || *sw != (switchRecord{To: "n2", Reason: v1alpha1.ReasonInitial,
		Message: "n2 selected as the initial active node", StartTime: sw.StartTime}) || !sw.StartTime.Equal(ptr.To(metav1.NewMicroTime(e.r.now()))) {
		t.Fatalf("switch record = %+v", sw)
	}
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonWaitingForGateway, "switching <none> -> n2: waiting for egress IPs on n2")
	e.expectCond(v1alpha1.ConditionActiveNodeElected, metav1.ConditionFalse, v1alpha1.ReasonInitial, "")
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ConditionActiveNodeElected, "")
	if ev := e.events(); !strings.Contains(ev, "Normal SwitchStarted") {
		t.Errorf("events = %q", ev)
	}

	// Still waiting while the agent has not reported.
	e.reconcile()
	e.expect("n2", "")

	// Phase 2 once the agent on n2 is ready.
	metrics.LastSwitchTimestamp.Reset()
	if n := testutil.CollectAndCount(metrics.LastSwitchTimestamp); n != 0 {
		t.Errorf("last_switch_timestamp_seconds exported %d series before a switch completed, want none", n)
	}
	countBefore, sumBefore := histogram(t, metrics.SwitchDuration.WithLabelValues(v1alpha1.ReasonInitial))
	start := e.r.now()
	e.r.Now = func() time.Time { return start.Add(3500 * time.Millisecond) }
	e.agentReports("n2", true, v1alpha1.ReasonEgressIPsConfigured, "1 egress IP(s) configured")
	e.reconcile()
	e.expect("n2", "n2")
	if e.switchRecord() != nil {
		t.Error("switch annotation not removed after completion")
	}
	if count, sum := histogram(t, metrics.SwitchDuration.WithLabelValues(v1alpha1.ReasonInitial)); count-countBefore != 1 || sum-sumBefore != 3.5 {
		t.Errorf("switch_duration_seconds{Initial}: count +%d, sum +%v, want +1, +3.5", count-countBefore, sum-sumBefore)
	}
	if got := testutil.ToFloat64(metrics.LastSwitchTimestamp.WithLabelValues()); got != 1_700_000_003.5 {
		t.Errorf("last_switch_timestamp_seconds = %v", got)
	}
	e.expectCond(v1alpha1.ConditionActiveNodeElected, metav1.ConditionTrue, v1alpha1.ReasonInitial, "n2 became active node: n2 selected")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionFalse, v1alpha1.ReasonCompleted, "switched <none> -> n2")
	e.expectCond(v1alpha1.ConditionActiveNodeReady, metav1.ConditionTrue, "KubeletReady", "n2 is Ready")
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonAsExpected, "")
	if ev := e.events(); !strings.Contains(ev, "Normal SwitchCompleted") {
		t.Errorf("events = %q", ev)
	}

	// A steady reconcile writes nothing.
	applies := e.status.applies
	e.reconcile()
	if e.status.applies != applies {
		t.Error("status re-applied without changes")
	}
}

func TestNoEgressNodeAtStart(t *testing.T) {
	e := newEnv(t, newEGWHA(""), testNode{"n1", true, true, false, true})
	e.reconcile()
	e.expect("", "")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonNoAvailableEgressNode, "n1: cilium-agent not ready")
	e.expectCond(v1alpha1.ConditionActiveNodeReady, metav1.ConditionUnknown, "NoActiveNode", "")
}

func TestFailover(t *testing.T) {
	e := steadyEnv(t, "n2", healthy("n1"), healthy("n2"), healthy("n3"))

	e.setNodeReady("n2", false)
	e.reconcile()
	// Phase 1: the label stays on n2 until n3 reports ready.
	e.expect("n3", "n2")
	if sw := e.switchRecord(); sw == nil || sw.From != "n2" || sw.Reason != v1alpha1.ReasonFailover || sw.Message != "n2 NotReady (NodeStatusUnknown)" {
		t.Fatalf("switch record = %+v", sw)
	}
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonWaitingForGateway, "switching n2 -> n3")
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ConditionSwitching, "Switching: switching n2 -> n3")
	if ev := e.events(); !strings.Contains(ev, "Warning SwitchStarted switching n2 -> n3 (Failover)") {
		t.Errorf("events = %q", ev)
	}

	// The old status written by n2 must not count as n3 being ready.
	e.reconcile()
	e.expect("n3", "n2")

	e.agentReports("n3", true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	e.reconcile()
	e.expect("n3", "n3")
	e.expectCond(v1alpha1.ConditionActiveNodeElected, metav1.ConditionTrue, v1alpha1.ReasonFailover,
		"n3 became active node, failover from n2: n2 NotReady (NodeStatusUnknown)")
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonAsExpected, "")

	// The recovered node does not get the role back.
	e.setNodeReady("n2", true)
	e.reconcile()
	e.expect("n3", "n3")

	// Wrap around from the last node to the first.
	e.setNodeReady("n3", false)
	e.reconcile()
	e.expect("n1", "n3")
}

func TestEgressNodeRemoved(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	n := &corev1.Node{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: "n1"}, n); err != nil {
		t.Fatal(err)
	}
	delete(n.Labels, "egress")
	if err := e.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	e.expect("n2", "n1")
	if sw := e.switchRecord(); sw.Reason != v1alpha1.ReasonEgressNodeRemoved {
		t.Fatalf("switch record = %+v", sw)
	}
}

func TestComponentsNotReadyDoNotSwitch(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	e.setPodReady(agentNS, "agent-n1", false)
	e.setPodReady(ciliumNS, "cilium-n1", false)
	e.reconcile()
	e.expect("n1", "n1")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionFalse, v1alpha1.ReasonCompleted, "")
}

func TestNoAvailableEgressNodeKeepsActive(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), testNode{"n2", true, true, true, false})
	e.setNodeReady("n1", false)
	e.reconcile()
	e.expect("n1", "n1")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonNoAvailableEgressNode,
		"n1 NotReady (NodeStatusUnknown), and no other available egress node")
	e.expectCond(v1alpha1.ConditionActiveNodeReady, metav1.ConditionFalse, "NodeStatusUnknown", "Kubelet stopped posting node status.")
	if ev := e.events(); strings.Count(ev, v1alpha1.ReasonNoAvailableEgressNode) != 1 {
		t.Errorf("events = %q", ev)
	}
	e.reconcile()
	if ev := e.events(); ev != "" {
		t.Errorf("repeated event: %q", ev)
	}

	// n2 becomes available: switch now.
	e.setPodReady(agentNS, "agent-n2", true)
	e.reconcile()
	e.expect("n2", "n1")

	// n1 recovers before n2 got ready: no switch back is forced.
	e.setNodeReady("n1", true)
	e.reconcile()
	e.expect("n2", "n1")
}

func TestManualSwitch(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"), healthy("n3"))
	egw := e.egw()
	egw.Spec.ActiveNode = "n3"
	if err := e.c.Update(context.Background(), egw); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	e.expect("n3", "n1")
	if sw := e.switchRecord(); sw == nil || sw.From != "n1" || sw.To != "n3" || sw.Reason != v1alpha1.ReasonManual {
		t.Fatalf("switch record = %+v", sw)
	}
	e.agentReports("n3", true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	e.reconcile()
	e.expect("n3", "n3")
	e.expectCond(v1alpha1.ConditionActiveNodeElected, metav1.ConditionTrue, v1alpha1.ReasonManual,
		"n3 became active node, manual switch from n1")
}

func TestManualSwitchToUnavailableNode(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), testNode{"n2", true, true, true, false})
	egw := e.egw()
	egw.Spec.ActiveNode = "n2"
	if err := e.c.Update(context.Background(), egw); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	e.expect("n1", "n1")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionFalse, v1alpha1.ReasonTargetUnavailable,
		"n2 is not available (egressgateway-ha agent not ready), spec.activeNode restored to n1")
	if ev := e.events(); !strings.Contains(ev, "Warning TargetUnavailable") {
		t.Errorf("events = %q", ev)
	}
	// The reason stays visible in the next reconciles.
	e.reconcile()
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionFalse, v1alpha1.ReasonTargetUnavailable, "")
}

func TestTargetFailsDuringSwitch(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"), healthy("n3"))
	e.setNodeReady("n1", false)
	e.reconcile()
	e.expect("n2", "n1")
	e.setNodeReady("n2", false)
	e.reconcile()
	e.expect("n3", "n1")
	if sw := e.switchRecord(); sw.From != "n1" || sw.To != "n3" {
		t.Fatalf("switch record = %+v", sw)
	}
}

func TestConflictWhileWaiting(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	e.setNodeReady("n1", false)
	e.reconcile()
	e.agentReports("n2", false, v1alpha1.ReasonEgressIPConflict, "10.0.0.100 is answered by aa:bb:cc:dd:ee:ff, not added")
	e.reconcile()
	e.expect("n2", "n1")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonEgressIPConflict,
		"switching n1 -> n2: 10.0.0.100 is answered by aa:bb:cc:dd:ee:ff, not added")
}

func TestResumeLabelMove(t *testing.T) {
	// The controller stopped after labelling n2 but before removing n1's labels.
	egw := newEGWHA("n2")
	egw.Annotations = map[string]string{SwitchAnnotation: `{"from":"n1","to":"n2","reason":"Failover","message":"n1 NotReady"}`}
	e := newEnv(t, egw, healthy("n1"), healthy("n2"))
	e.labelNode("n1")
	e.setLabel(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}}, true)
	e.expect("n2", "n1,n2(Node)")
	e.reconcile()
	e.expect("n2", "n2")
	e.expectCond(v1alpha1.ConditionActiveNodeElected, metav1.ConditionTrue, v1alpha1.ReasonFailover, "failover from n1")
}

func TestStrayLabelsRemoved(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	e.setLabel(&ciliumv2.CiliumNode{ObjectMeta: metav1.ObjectMeta{Name: "n2"}}, true)
	e.reconcile()
	e.expect("n1", "n1")
}

func TestClearedActiveNodeKeepsLabelledNode(t *testing.T) {
	e := steadyEnv(t, "n2", healthy("n1"), healthy("n2"))
	egw := e.egw()
	egw.Spec.ActiveNode = ""
	if err := e.c.Update(context.Background(), egw); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	e.expect("n2", "n2")
}

func TestCreateDefault(t *testing.T) {
	e := newEnv(t, nil, healthy("n1"))
	e.reconcile() // no default spec: nothing happens
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.SingletonName}, &v1alpha1.EgressGatewayHA{}); err == nil {
		t.Fatal("created without a default spec")
	}
	spec := newEGWHA("n9").Spec
	e.r.Config.Default = &spec
	e.reconcile()
	if got := e.egw(); got.Spec.ActiveNode != "" || got.Spec.Interface != "eth0" {
		t.Fatalf("created spec = %+v", got.Spec)
	}
}

func TestReadsEGWHAAndLabelsWithoutCache(t *testing.T) {
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	// The cached client must not be used to read EgressGatewayHA or the active labels.
	e.r.Reader = e.c
	e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.EgressGatewayHA); ok {
				return fmt.Errorf("EgressGatewayHA read from the cache")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lo := &client.ListOptions{}
			lo.ApplyOptions(opts)
			if lo.LabelSelector != nil && !lo.LabelSelector.Empty() {
				if _, ok := list.(*corev1.PodList); !ok {
					return fmt.Errorf("active labels read from the cache")
				}
			}
			return c.List(ctx, list, opts...)
		},
	})
	e.setNodeReady("n1", false)
	e.reconcile()
	e.expect("n2", "n1")
}

// fakeProber reports every target as reachable unless a result is set.
type fakeProber struct {
	targets map[string]netip.Addr
	results map[string]probe.Result
}

func (f *fakeProber) SetTargets(t map[string]netip.Addr) { f.targets = t }

func (f *fakeProber) Get(name string) (probe.Result, bool) {
	ip, ok := f.targets[name]
	if !ok {
		return probe.Result{}, false
	}
	if r, ok := f.results[name]; ok {
		r.Addr = ip.String() + ":10250"
		return r, true
	}
	return probe.Result{Addr: ip.String() + ":10250", Probed: true, Threshold: 3}, true
}

func (f *fakeProber) fail(name string, failures int) {
	f.results[name] = probe.Result{Probed: true, ConsecutiveFailures: failures, Threshold: 3, LastError: "i/o timeout"}
}

// probeEnv returns a steady environment on active with all probes succeeding.
func probeEnv(t *testing.T, active string, nodes ...testNode) (*env, *fakeProber) {
	t.Helper()
	e := newEnv(t, newEGWHA(active), nodes...)
	p := &fakeProber{results: map[string]probe.Result{}}
	e.r.Prober = p
	e.labelNode(active)
	e.agentReports(active, true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	e.reconcile()
	e.expect(active, active)
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonAsExpected, "")
	e.events()
	return e, p
}

func TestProbeTargetsAndEgressNodesStatus(t *testing.T) {
	e, p := probeEnv(t, "n1", healthy("n1"), healthy("n2"), testNode{"n3", false, true, true, true})
	if len(p.targets) != 2 || p.targets["n1"].String() != "10.0.0.1" || p.targets["n2"].String() != "10.0.0.2" {
		t.Fatalf("targets = %v, want the egress nodes n1 and n2", p.targets)
	}
	e.expectCond(v1alpha1.ConditionActiveNodeReachable, metav1.ConditionTrue, v1alpha1.ReasonProbeSucceeded, "probe to 10.0.0.1:10250 succeeded")

	t0 := e.r.now().UTC()
	at := func(d time.Duration) metav1.Time { return metav1.NewTime(t0.Add(d)) }
	expectNodes := func(want ...v1alpha1.EgressNodeStatus) {
		t.Helper()
		got := e.egw().Status.EgressNodes
		if len(got) != len(want) {
			t.Fatalf("status.egressNodes = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i].Name != want[i].Name || got[i].Reachable != want[i].Reachable ||
				!got[i].LastTransitionTime.Equal(&want[i].LastTransitionTime) || got[i].Message != want[i].Message {
				t.Fatalf("status.egressNodes = %+v, want %+v", got, want)
			}
		}
	}
	expectNodes(v1alpha1.EgressNodeStatus{Name: "n1", Reachable: true, LastTransitionTime: at(0)},
		v1alpha1.EgressNodeStatus{Name: "n2", Reachable: true, LastTransitionTime: at(0)})

	// n2 becomes unreachable: only its transition time changes.
	e.r.Now = func() time.Time { return t0.Add(time.Minute) }
	p.fail("n2", 1)
	e.reconcile()
	failed := v1alpha1.EgressNodeStatus{Name: "n2", Reachable: false, LastTransitionTime: at(time.Minute),
		Message: "probe to 10.0.0.2:10250 failed: i/o timeout"}
	expectNodes(v1alpha1.EgressNodeStatus{Name: "n1", Reachable: true, LastTransitionTime: at(0)}, failed)

	// More failures change neither the transition time nor the message, so status is not written.
	e.r.Now = func() time.Time { return t0.Add(2 * time.Minute) }
	p.fail("n2", 5)
	applies := e.status.applies
	e.reconcile()
	if e.status.applies != applies {
		t.Error("status written although no egress node changed")
	}
	if got := testutil.ToFloat64(metrics.EgressNodeProbeConsecutiveFailures.WithLabelValues("n2")); got != 5 {
		t.Errorf("egress_node_probe_consecutive_failures{n2} = %v, want 5", got)
	}
	expectNodes(v1alpha1.EgressNodeStatus{Name: "n1", Reachable: true, LastTransitionTime: at(0)}, failed)

	// After a controller restart the probes have no result yet: the recorded
	// state is kept, and the first results do not change the transition times.
	e.r.Now = func() time.Time { return t0.Add(3 * time.Minute) }
	p.results["n1"] = probe.Result{Threshold: 3}
	p.results["n2"] = probe.Result{Threshold: 3}
	e.reconcile()
	expectNodes(v1alpha1.EgressNodeStatus{Name: "n1", Reachable: true, LastTransitionTime: at(0)}, failed)
	delete(p.results, "n1")
	p.fail("n2", 1)
	e.reconcile()
	expectNodes(v1alpha1.EgressNodeStatus{Name: "n1", Reachable: true, LastTransitionTime: at(0)}, failed)
}

func TestNodeChangeLogs(t *testing.T) {
	e, p := probeEnv(t, "n1", healthy("n1"), healthy("n2"), healthy("n3"))
	e.logs = &[]string{}
	// logged returns the verbosity of the log line containing all of subs, or -1.
	logged := func(subs ...string) int {
		for _, l := range *e.logs {
			if all(l, subs) {
				if strings.Contains(l, `"v"=1`) {
					return 1
				}
				return 0
			}
		}
		return -1
	}
	step := func(name string, failures int) {
		*e.logs = nil
		if failures == 0 {
			delete(p.results, name)
		} else {
			p.fail(name, failures)
		}
		e.reconcile()
	}

	step("n2", 1)
	if v := logged(`"node"="n2"`, "TCP probe failed", `"failures"=1`); v != 0 {
		t.Errorf("first failure: verbosity %d, want INFO; logs %v", v, *e.logs)
	}
	step("n2", 2)
	if v := logged(`"node"="n2"`, "TCP probe failed", `"failures"=2`); v != 1 {
		t.Errorf("second failure: verbosity %d, want DEBUG; logs %v", v, *e.logs)
	}
	step("n2", 3)
	if v := logged(`"node"="n2"`, "failure threshold reached"); v != 0 {
		t.Errorf("threshold: verbosity %d, want INFO; logs %v", v, *e.logs)
	}
	step("n2", 0)
	if v := logged(`"node"="n2"`, "TCP probe recovered", `"previousFailures"=3`); v != 0 {
		t.Errorf("recovered: verbosity %d, want INFO; logs %v", v, *e.logs)
	}
	if v := logged("reconciled"); v != 1 {
		t.Errorf("summary: verbosity %d, want DEBUG; logs %v", v, *e.logs)
	}

	// A failover logs the Events at INFO.
	step("n1", 3)
	if v := logged("switching n1 -> n2 (Failover)", `"event"="SwitchStarted"`); v != 0 {
		t.Errorf("switch started: verbosity %d, want INFO; logs %v", v, *e.logs)
	}
}

func all(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func TestProbeFailover(t *testing.T) {
	e, p := probeEnv(t, "n1", healthy("n1"), healthy("n2"), healthy("n3"))

	// Below the threshold: no switch, the condition stays True with the count.
	p.fail("n1", 2)
	e.reconcile()
	e.expect("n1", "n1")
	e.expectCond(v1alpha1.ConditionActiveNodeReachable, metav1.ConditionTrue, v1alpha1.ReasonProbeSucceeded,
		"2/3 probes to 10.0.0.1:10250 failed: i/o timeout")

	// The new active node must pass its last probe: n2 is skipped.
	p.fail("n2", 1)
	p.fail("n1", 3)
	e.reconcile()
	e.expect("n3", "n1")
	if sw := e.switchRecord(); sw == nil || sw.Reason != v1alpha1.ReasonFailover ||
		sw.Message != "n1: 3/3 probes to 10.0.0.1:10250 failed: i/o timeout" {
		t.Fatalf("switch record = %+v", sw)
	}
	e.agentReports("n3", true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	e.reconcile()
	e.expect("n3", "n3")
	e.expectCond(v1alpha1.ConditionActiveNodeElected, metav1.ConditionTrue, v1alpha1.ReasonFailover,
		"n3 became active node, failover from n1: n1: 3/3 probes")
	e.expectCond(v1alpha1.ConditionActiveNodeReachable, metav1.ConditionTrue, v1alpha1.ReasonProbeSucceeded, "10.0.0.3:10250")
}

func TestAllEgressNodesUnreachableDoesNotSwitch(t *testing.T) {
	e, p := probeEnv(t, "n1", healthy("n1"), healthy("n2"))
	p.fail("n1", 3)
	p.fail("n2", 3)
	e.reconcile()
	e.expect("n1", "n1")
	e.expectCond(v1alpha1.ConditionActiveNodeReachable, metav1.ConditionFalse, v1alpha1.ReasonProbeFailed, "3/3 probes to 10.0.0.1:10250 failed")
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonNoAvailableEgressNode,
		"no other egress node is reachable from the controller either")
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ConditionSwitching, "")
	if ev := e.events(); !strings.Contains(ev, "Warning NoAvailableEgressNode") {
		t.Errorf("events = %q", ev)
	}

	// Another egress node reachable but not usable: a plain NoAvailableEgressNode.
	p.fail("n2", 0)
	e.setPodReady(agentNS, "agent-n2", false)
	e.reconcile()
	e.expectCond(v1alpha1.ConditionSwitching, metav1.ConditionTrue, v1alpha1.ReasonNoAvailableEgressNode,
		"and no other available egress node")
}

func TestUnprobedActiveKeepsReachableCondition(t *testing.T) {
	e, _ := probeEnv(t, "n1", healthy("n1"), healthy("n2"))
	before := e.cond(v1alpha1.ConditionActiveNodeReachable)
	// A restarted controller has no probe result yet.
	e.r.Prober = &fakeProber{results: map[string]probe.Result{"n1": {}, "n2": {}}}
	applies := e.status.applies
	e.reconcile()
	if c := e.cond(v1alpha1.ConditionActiveNodeReachable); c.Status != before.Status || c.Message != before.Message {
		t.Fatalf("ActiveNodeReachable = %+v, want unchanged %+v", c, before)
	}
	e.expect("n1", "n1")
	if e.status.applies != applies+1 {
		// Only status.egressNodes changes (both unprobed, so unreachable).
		t.Fatalf("applies = %d, want %d", e.status.applies, applies+1)
	}
}

func TestSwitchRecordWithoutStartTime(t *testing.T) {
	// A switch started by an older version has no startTime: no duration is observed.
	egw := newEGWHA("n2")
	egw.Annotations = map[string]string{SwitchAnnotation: `{"from":"n1","to":"n2","reason":"Failover"}`}
	e := newEnv(t, egw, healthy("n1"), healthy("n2"))
	e.labelNode("n2")
	e.agentReports("n2", true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	countBefore, _ := histogram(t, metrics.SwitchDuration.WithLabelValues(v1alpha1.ReasonFailover))
	e.reconcile()
	e.expect("n2", "n2")
	if e.switchRecord() != nil {
		t.Error("switch annotation not removed after completion")
	}
	if count, _ := histogram(t, metrics.SwitchDuration.WithLabelValues(v1alpha1.ReasonFailover)); count != countBefore {
		t.Errorf("switch_duration_seconds{Failover} observed %d samples, want none", count-countBefore)
	}
	if got := testutil.ToFloat64(metrics.LastSwitchTimestamp.WithLabelValues()); got != 1_700_000_000 {
		t.Errorf("last_switch_timestamp_seconds = %v", got)
	}
}

func TestMetricsAndComponentEvents(t *testing.T) {
	before := testutil.ToFloat64(metrics.SwitchesTotal.WithLabelValues(v1alpha1.ReasonFailover))
	e := steadyEnv(t, "n1", healthy("n1"), healthy("n2"))
	if got := testutil.ToFloat64(metrics.ActiveNode.WithLabelValues("n1")); got != 1 {
		t.Errorf("active_node{n1} = %v", got)
	}
	if got := testutil.ToFloat64(metrics.Condition.WithLabelValues(v1alpha1.ConditionReady, "True", v1alpha1.ReasonAsExpected)); got != 1 {
		t.Errorf("condition{Ready,True} = %v", got)
	}

	// Agent not ready on the active node: one Warning Event, a metric, no switch.
	e.setPodReady(agentNS, "agent-n1", false)
	e.reconcile()
	e.reconcile()
	e.expect("n1", "n1")
	if ev := e.events(); strings.Count(ev, "Warning ActiveNodeAgentNotReady") != 1 {
		t.Errorf("events = %q", ev)
	}
	if got := testutil.ToFloat64(metrics.ActiveNodeComponentReady.WithLabelValues("agent")); got != 0 {
		t.Errorf("active_node_component_ready{agent} = %v", got)
	}
	e.setPodReady(agentNS, "agent-n1", true)

	// A failover is counted, and managed policies get a Warning Event once.
	if err := e.c.Create(context.Background(), &ciliumv2.CiliumEgressGatewayPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: ciliumv2.CiliumEgressGatewayPolicySpec{EgressGateway: &ciliumv2.EgressGateway{
			NodeSelector: &slimv1.LabelSelector{MatchLabels: map[string]slimv1.MatchLabelsValue{activeLabel.Key: slimv1.MatchLabelsValue(activeLabel.Value)}}}},
	}); err != nil {
		t.Fatal(err)
	}
	e.setNodeReady("n1", false)
	e.reconcile()
	e.reconcile()
	if got := testutil.ToFloat64(metrics.SwitchesTotal.WithLabelValues(v1alpha1.ReasonFailover)) - before; got != 1 {
		t.Errorf("switches_total{Failover} increased by %v, want 1", got)
	}
	if ev := e.events(); strings.Count(ev, "Warning EgressGatewayNotReady") != 1 {
		t.Errorf("policy events = %q", ev)
	}
}

func TestCiliumAgentCheckDisabled(t *testing.T) {
	// n2's cilium-agent is not ready: skipped when the check is on.
	e := steadyEnv(t, "n1", healthy("n1"), testNode{"n2", true, true, false, true})
	e.r.Config.CiliumAgentCheck = false
	e.setNodeReady("n1", false)
	e.reconcile()
	e.expect("n2", "n1")
	if ev := e.events(); strings.Contains(ev, "CiliumAgentNotReady") {
		t.Errorf("events = %q", ev)
	}
}

func TestEgressNodeProbeDisabled(t *testing.T) {
	e, p := probeEnv(t, "n1", healthy("n1"), healthy("n2"))
	e.expectCond(v1alpha1.ConditionActiveNodeReachable, metav1.ConditionTrue, v1alpha1.ReasonProbeSucceeded, "")
	p.fail("n1", 3)
	// Disabling the probe drops its condition and status.egressNodes, and a
	// failing probe no longer switches.
	e.r.Prober = nil
	e.reconcile()
	e.expect("n1", "n1")
	if c := meta.FindStatusCondition(e.egw().Status.Conditions, v1alpha1.ConditionActiveNodeReachable); c != nil {
		t.Errorf("ActiveNodeReachable = %+v, want removed", c)
	}
	if got := e.egw().Status.EgressNodes; len(got) != 0 {
		t.Errorf("status.egressNodes = %v, want empty", got)
	}
	e.expectCond(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonAsExpected, "")
}

// n1 is active, n2 and n3 do not match egressNodeSelector. After n2 is
// labelled it becomes available, and a failure of n1 switches to n2.
func TestStateLogsAndFailoverToNewlyLabelledNode(t *testing.T) {
	e := newEnv(t, newEGWHA("n1"), healthy("n1"),
		testNode{"n2", false, true, true, true}, testNode{"n3", false, true, true, true})
	p := &fakeProber{results: map[string]probe.Result{}}
	e.r.Prober = p
	e.labelNode("n1")
	e.agentReports("n1", true, v1alpha1.ReasonEgressIPsConfigured, "configured")
	e.logs = &[]string{}
	find := func(subs ...string) []string {
		var out []string
		for _, l := range *e.logs {
			if all(l, subs) && strings.Contains(l, `"v"=0`) {
				out = append(out, l)
			}
		}
		return out
	}

	e.reconcile()
	if got := find(`"msg"="egress gateway state after start"`, `"activeNode"="n1"`, `"egressNodes"={"n1"="available"}`); len(got) != 1 {
		t.Errorf("first reconcile: state not logged; logs %q", *e.logs)
	}
	if got := find("egress node added"); len(got) != 0 {
		t.Errorf("first reconcile logs each egress node: %q", got)
	}

	*e.logs = nil
	e.reconcile()
	if got := find("egress gateway state"); len(got) != 0 {
		t.Errorf("unchanged state logged again: %q", got)
	}

	n := &corev1.Node{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: "n2"}, n); err != nil {
		t.Fatal(err)
	}
	n.Labels = map[string]string{"egress": "true"}
	if err := e.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	*e.logs = nil
	e.reconcile()
	if got := find(`"msg"="egress node added"`, `"node"="n2"`); len(got) != 1 {
		t.Errorf("n2 labelled: logs %q", *e.logs)
	}
	if got := find(`"msg"="egress gateway state"`, `"egressNodes"={"n1"="available" "n2"="available"}`); len(got) != 1 {
		t.Errorf("n2 labelled: state not logged; logs %q", *e.logs)
	}

	p.fail("n1", 3)
	*e.logs = nil
	e.reconcile()
	if got := e.egw().Spec.ActiveNode; got != "n2" {
		t.Fatalf("activeNode = %q after n1 failed, want n2", got)
	}
	if got := find(`"msg"="egress gateway state"`, `"activeNode"="n2"`); len(got) != 1 {
		t.Errorf("failover: state not logged; logs %q", *e.logs)
	}
}
