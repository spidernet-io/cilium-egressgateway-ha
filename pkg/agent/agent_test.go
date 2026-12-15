// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	slimv1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/meta/v1"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/spidernet-io/cilium-egressgateway-ha/api/v1alpha1"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/k8s"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/metrics"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/netops"
)

// A non-default active label checks that the configured label is used everywhere.
var activeLabel = k8s.ActiveLabel{Key: "example.com/active", Value: "yes"}

const node = "node1"

var (
	ip200 = netip.MustParseAddr("172.18.0.200")
	ip201 = netip.MustParseAddr("172.18.0.201")
	ip202 = netip.MustParseAddr("172.18.0.202")
)

type fakeOps struct {
	ifaces    map[string][]netip.Addr
	conflicts map[netip.Addr]string
	detected  []netip.Addr
	announced []netip.Addr
	// found is returned by FindInterface; empty means not found.
	found     string
	findInput []netip.Addr
	// addErr and announceErr make Add and Announce fail.
	addErr, announceErr error
}

func newFakeOps() *fakeOps {
	return &fakeOps{ifaces: map[string][]netip.Addr{"eth0": nil, "eth1": nil}, conflicts: map[netip.Addr]string{}}
}

func (f *fakeOps) List(iface string) ([]netip.Addr, error) {
	ips, ok := f.ifaces[iface]
	if !ok {
		return nil, netops.ErrInterfaceNotFound
	}
	return slices.Clone(ips), nil
}

func (f *fakeOps) ListAll() (map[string][]netip.Addr, error) {
	out := map[string][]netip.Addr{}
	for k, v := range f.ifaces {
		if len(v) > 0 {
			out[k] = slices.Clone(v)
		}
	}
	return out, nil
}

func (f *fakeOps) Add(iface string, ip netip.Addr) error {
	if f.addErr != nil {
		return f.addErr
	}
	if _, ok := f.ifaces[iface]; !ok {
		return netops.ErrInterfaceNotFound
	}
	if !slices.Contains(f.ifaces[iface], ip) {
		f.ifaces[iface] = append(f.ifaces[iface], ip)
	}
	return nil
}

func (f *fakeOps) Del(iface string, ip netip.Addr) error {
	f.ifaces[iface] = slices.DeleteFunc(f.ifaces[iface], func(a netip.Addr) bool { return a == ip })
	return nil
}

func (f *fakeOps) Detect(_ context.Context, _ string, ip netip.Addr) error {
	f.detected = append(f.detected, ip)
	if mac, ok := f.conflicts[ip]; ok {
		hw, _ := net.ParseMAC(mac)
		return &netops.Conflict{IP: ip, MAC: hw}
	}
	return nil
}

func (f *fakeOps) FindInterface(ips []netip.Addr) (string, error) {
	f.findInput = ips
	if f.found == "" {
		return "", fmt.Errorf("%w: no match", netops.ErrInterfaceNotFound)
	}
	return f.found, nil
}

func (f *fakeOps) Announce(_ string, ip netip.Addr) error {
	if f.announceErr != nil {
		return f.announceErr
	}
	f.announced = append(f.announced, ip)
	return nil
}

// fakeStatus records applied status and writes it back so the next reconcile sees it.
type fakeStatus struct {
	c       client.Client
	applies int
	active  *v1alpha1.ActiveNodeStatus
	cond    metav1.Condition
}

func (s *fakeStatus) Apply(ctx context.Context, active *v1alpha1.ActiveNodeStatus, cond metav1.Condition) error {
	s.applies++
	s.active, s.cond = active, cond
	egw := &v1alpha1.EgressGatewayHA{}
	if err := s.c.Get(ctx, client.ObjectKey{Name: v1alpha1.SingletonName}, egw); err != nil {
		return err
	}
	egw.Status.ActiveNode = active
	meta.SetStatusCondition(&egw.Status.Conditions, cond)
	return s.c.Status().Update(ctx, egw)
}

func egwha(active string) *v1alpha1.EgressGatewayHA {
	return &v1alpha1.EgressGatewayHA{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.SingletonName, Generation: 1},
		Spec: v1alpha1.EgressGatewayHASpec{
			EgressNodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"egress": "true"}},
			Interface:          "eth0",
			EgressIPs:          []string{"172.18.0.200-172.18.0.210"},
			ActiveNode:         active,
		},
	}
}

func policy(name, egressIP string, managed bool) *ciliumv2.CiliumEgressGatewayPolicy {
	sel := map[string]slimv1.MatchLabelsValue{"other": "x"}
	if managed {
		sel = map[string]slimv1.MatchLabelsValue{activeLabel.Key: slimv1.MatchLabelsValue(activeLabel.Value)}
	}
	return &ciliumv2.CiliumEgressGatewayPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: ciliumv2.CiliumEgressGatewayPolicySpec{EgressGateway: &ciliumv2.EgressGateway{
			NodeSelector: &slimv1.LabelSelector{MatchLabels: sel},
			EgressIP:     egressIP,
		}},
	}
}

type env struct {
	r      *Reconciler
	c      client.Client
	ops    *fakeOps
	status *fakeStatus
	now    time.Time
	// logs holds the info logs of the reconciles.
	logs []string
}

func newEnv(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) *env {
	t.Helper()
	objs = append(objs,
		&ciliumv2.CiliumNode{ObjectMeta: metav1.ObjectMeta{Name: node}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node, Labels: map[string]string{"egress": "true"}}},
	)
	b := fake.NewClientBuilder().WithScheme(k8s.NewScheme()).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.EgressGatewayHA{})
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	c := b.Build()
	e := &env{c: c, ops: newFakeOps(), status: &fakeStatus{c: c}, now: time.Unix(1_700_000_000, 0)}
	e.r = &Reconciler{Client: c, Ops: e.ops, Status: e.status, Now: func() time.Time { return e.now },
		Config: Config{NodeName: node, ActiveLabel: activeLabel, ReconcileInterval: 10 * time.Second}}
	return e
}

func (e *env) reconcile(t *testing.T) error {
	t.Helper()
	log := funcr.New(func(_, args string) { e.logs = append(e.logs, args) }, funcr.Options{})
	res, err := e.r.Reconcile(logf.IntoContext(context.Background(), log), reconcile.Request{})
	// On errors controller-runtime retries with backoff instead.
	if err == nil && (res.RequeueAfter != e.r.requeue().RequeueAfter || res.RequeueAfter == 0) {
		t.Errorf("RequeueAfter = %v", res.RequeueAfter)
	}
	return err
}

// takeLogs returns the info logs since the last call that contain all of the
// given substrings, and clears the logs.
func (e *env) takeLogs(subs ...string) []string {
	var out []string
	for _, l := range e.logs {
		if !slices.ContainsFunc(subs, func(s string) bool { return !strings.Contains(l, s) }) {
			out = append(out, l)
		}
	}
	e.logs = nil
	return out
}

func (e *env) setActiveNode(t *testing.T, active string) {
	t.Helper()
	egw := &v1alpha1.EgressGatewayHA{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: v1alpha1.SingletonName}, egw); err != nil {
		t.Fatal(err)
	}
	egw.Spec.ActiveNode = active
	if err := e.c.Update(context.Background(), egw); err != nil {
		t.Fatal(err)
	}
}

func (e *env) syncedAnnotation(t *testing.T) string {
	t.Helper()
	cn := &ciliumv2.CiliumNode{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Name: node}, cn); err != nil {
		t.Fatal(err)
	}
	return cn.Annotations[SyncedAnnotation]
}

func TestActiveNodeConfiguresEgressIPs(t *testing.T) {
	e := newEnv(t, nil, egwha(node),
		policy("a", "172.18.0.201", true),
		policy("b", "172.18.0.200", true),
		policy("c", "172.18.0.200", true),  // shared IP
		policy("d", "172.18.0.205", false), // not managed
		policy("e", "10.0.0.1", true),      // not allowed by spec.egressIPs
		policy("f", "", true),              // no egressIP
	)
	if e.r.ReadyCheck(nil) == nil {
		t.Error("ready before first sync")
	}
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if e.r.ReadyCheck(nil) != nil {
		t.Error("not ready after first sync")
	}
	if want := []netip.Addr{ip200, ip201}; !slices.Equal(e.ops.ifaces["eth0"], want) ||
		!slices.Equal(e.ops.detected, want) || !slices.Equal(e.ops.announced, want) {
		t.Fatalf("eth0=%v detected=%v announced=%v, want %v", e.ops.ifaces["eth0"], e.ops.detected, e.ops.announced, want)
	}
	if e.syncedAnnotation(t) == "" {
		t.Error("CiliumNode annotation not patched after adding egress IPs")
	}
	s := e.status
	if s.applies != 1 || s.active.Name != node || !s.active.Ready ||
		!slices.Equal(s.active.EgressIPs, []string{"172.18.0.200", "172.18.0.201"}) {
		t.Fatalf("status = %d applies, %+v", s.applies, s.active)
	}
	if s.cond.Type != v1alpha1.ConditionGatewayReady || s.cond.Status != metav1.ConditionTrue ||
		s.cond.Reason != v1alpha1.ReasonEgressIPsConfigured || s.cond.ObservedGeneration != 1 {
		t.Fatalf("condition = %+v", s.cond)
	}

	// A steady state reconcile does not probe, patch or write status again.
	e.ops.detected, e.ops.announced = nil, nil
	if err := e.c.Patch(context.Background(), &ciliumv2.CiliumNode{ObjectMeta: metav1.ObjectMeta{Name: node}},
		client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":null}}`))); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if len(e.ops.detected) != 0 || len(e.ops.announced) != 0 || e.status.applies != 1 || e.syncedAnnotation(t) != "" {
		t.Errorf("steady state: detected=%v announced=%v applies=%d annotation=%q",
			e.ops.detected, e.ops.announced, e.status.applies, e.syncedAnnotation(t))
	}

	// An egress IP removed by someone else is added back.
	_ = e.ops.Del("eth0", ip201)
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(e.ops.ifaces["eth0"], ip201) || e.syncedAnnotation(t) == "" {
		t.Errorf("removed IP not restored: eth0=%v", e.ops.ifaces["eth0"])
	}
}

func TestActiveNodeWithoutManagedPolicy(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("d", "172.18.0.205", false))
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if len(e.ops.ifaces["eth0"]) != 0 || !e.status.active.Ready ||
		e.status.cond.Status != metav1.ConditionTrue || e.status.cond.Reason != v1alpha1.ReasonNoManagedPolicy {
		t.Fatalf("ifaces = %v, status = %+v, condition = %+v", e.ops.ifaces, e.status.active, e.status.cond)
	}
}

func TestActiveNodeKeepsExistingIPsWithoutDAD(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("a", "172.18.0.200", true))
	e.ops.ifaces["eth0"] = []netip.Addr{ip200}
	// The IP left by the previous agent answers ARP itself; it must not be treated as a conflict.
	e.ops.conflicts[ip200] = "aa:bb:cc:dd:ee:ff"
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if len(e.ops.detected) != 0 || e.syncedAnnotation(t) != "" || !e.status.active.Ready {
		t.Errorf("detected=%v annotation=%q status=%+v", e.ops.detected, e.syncedAnnotation(t), e.status.active)
	}
}

func TestActiveNodeConflict(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("a", "172.18.0.200", true), policy("b", "172.18.0.201", true))
	e.ops.conflicts[ip200] = "aa:bb:cc:dd:ee:ff"
	conflictsBefore := testutil.ToFloat64(metrics.AgentConflictsTotal.WithLabelValues("172.18.0.200"))
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.ops.ifaces["eth0"], []netip.Addr{ip201}) {
		t.Fatalf("eth0 = %v, want only %s", e.ops.ifaces["eth0"], ip201)
	}
	if got := testutil.ToFloat64(metrics.AgentConflictsTotal.WithLabelValues("172.18.0.200")) - conflictsBefore; got != 1 {
		t.Errorf("agent_dad_conflicts_total = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AgentEgressIP.WithLabelValues("eth0", "172.18.0.201")); got != 1 {
		t.Errorf("agent_egress_ip{172.18.0.201} = %v, want 1", got)
	}
	s := e.status
	if s.active.Ready || !slices.Equal(s.active.EgressIPs, []string{"172.18.0.201"}) ||
		s.cond.Status != metav1.ConditionFalse || s.cond.Reason != v1alpha1.ReasonEgressIPConflict ||
		s.cond.Message != "172.18.0.200 is answered by aa:bb:cc:dd:ee:ff, not added" {
		t.Fatalf("status = %+v, condition = %+v", s.active, s.cond)
	}
	firstTransition := s.cond.LastTransitionTime

	// The conflict goes away: the IP is added and the condition transitions.
	delete(e.ops.conflicts, ip200)
	e.now = e.now.Add(time.Minute)
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !s.active.Ready || s.cond.Status != metav1.ConditionTrue || s.cond.LastTransitionTime.Equal(&firstTransition) {
		t.Fatalf("after conflict resolved: status = %+v, condition = %+v", s.active, s.cond)
	}
}

func TestOperationErrorMetrics(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("a", "172.18.0.200", true))
	addBefore := testutil.ToFloat64(metrics.AgentIPOperationErrorsTotal.WithLabelValues(metrics.OpAdd))
	garpBefore := testutil.ToFloat64(metrics.AgentGARPFailuresTotal)

	e.ops.addErr = errors.New("operation not permitted")
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.AgentIPOperationErrorsTotal.WithLabelValues(metrics.OpAdd)) - addBefore; got != 1 {
		t.Errorf("agent_ip_operation_errors_total{add} increased by %v, want 1", got)
	}
	if e.status.cond.Reason != v1alpha1.ReasonConfigureFailed {
		t.Errorf("condition = %+v, want ConfigureFailed", e.status.cond)
	}

	// The IP is added but the GARP fails: counted, the IP stays configured.
	e.ops.addErr = nil
	e.ops.announceErr = errors.New("network is down")
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.AgentGARPFailuresTotal) - garpBefore; got != 1 {
		t.Errorf("agent_garp_failures_total increased by %v, want 1", got)
	}
	if !e.status.active.Ready {
		t.Errorf("status = %+v, want ready", e.status.active)
	}
}

func TestActiveNodeInterfaceNotFound(t *testing.T) {
	obj := egwha(node)
	obj.Spec.Interface = "missing0"
	e := newEnv(t, nil, obj, policy("a", "172.18.0.200", true))
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if e.status.active.Ready || e.status.cond.Reason != v1alpha1.ReasonInterfaceNotFound ||
		!strings.Contains(e.status.cond.Message, "interface missing0 not found on node1") {
		t.Fatalf("status = %+v, condition = %+v", e.status.active, e.status.cond)
	}
}

func TestActiveNodeDetectsInterface(t *testing.T) {
	obj := egwha(node)
	obj.Spec.Interface = ""
	e := newEnv(t, nil, obj, policy("a", "172.18.0.201", true))
	e.ops.found = "eth1"
	e.ops.ifaces["eth0"] = []netip.Addr{ip200} // left on a previously used interface
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.ops.findInput, []netip.Addr{ip201, ip200}) {
		t.Errorf("FindInterface input = %v, want desired IPs, then range starts", e.ops.findInput)
	}
	if !slices.Equal(e.ops.ifaces["eth1"], []netip.Addr{ip201}) || len(e.ops.ifaces["eth0"]) != 0 {
		t.Fatalf("ifaces = %v", e.ops.ifaces)
	}
	if !e.status.active.Ready || !strings.Contains(e.status.cond.Message, "on eth1 (auto-detected) of node1") {
		t.Fatalf("status = %+v, condition = %+v", e.status.active, e.status.cond)
	}
}

func TestActiveNodeInterfaceNotDetectedKeepsIPs(t *testing.T) {
	obj := egwha(node)
	obj.Spec.Interface = ""
	e := newEnv(t, nil, obj, policy("a", "172.18.0.200", true))
	e.ops.ifaces["eth0"] = []netip.Addr{ip200}
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.ops.ifaces["eth0"], []netip.Addr{ip200}) {
		t.Fatalf("egress IPs changed: %v", e.ops.ifaces)
	}
	if e.status.active.Ready || e.status.cond.Reason != v1alpha1.ReasonInterfaceNotFound ||
		!strings.Contains(e.status.cond.Message, "set spec.interface") {
		t.Fatalf("status = %+v, condition = %+v", e.status.active, e.status.cond)
	}
}

func TestActiveNodeRemovesStaleIPs(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("a", "172.18.0.200", true))
	e.ops.ifaces["eth0"] = []netip.Addr{ip200, ip202} // 202 is no longer used by any policy
	e.ops.ifaces["eth1"] = []netip.Addr{ip201}        // left on the previous spec.interface
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.ops.ifaces["eth0"], []netip.Addr{ip200}) || len(e.ops.ifaces["eth1"]) != 0 {
		t.Fatalf("ifaces = %v", e.ops.ifaces)
	}
}

func TestStandbyNodeReleasesIPs(t *testing.T) {
	for _, active := range []string{"node2", ""} {
		e := newEnv(t, nil, egwha(active), policy("a", "172.18.0.200", true))
		e.ops.ifaces["eth0"] = []netip.Addr{ip200}
		e.ops.ifaces["eth1"] = []netip.Addr{ip201}
		if err := e.reconcile(t); err != nil {
			t.Fatal(err)
		}
		if all, _ := e.ops.ListAll(); len(all) != 0 || e.status.applies != 0 {
			t.Errorf("activeNode=%q: ifaces=%v applies=%d", active, all, e.status.applies)
		}
	}
}

func TestKeepsStateWhenAPIUnavailable(t *testing.T) {
	failGet := &interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("connection refused")
	}}
	e := newEnv(t, failGet, egwha("node2"))
	e.ops.ifaces["eth0"] = []netip.Addr{ip200}
	if err := e.reconcile(t); err == nil {
		t.Fatal("want error")
	}
	if !slices.Equal(e.ops.ifaces["eth0"], []netip.Addr{ip200}) || e.r.ReadyCheck(nil) == nil {
		t.Errorf("eth0=%v ready=%v", e.ops.ifaces["eth0"], e.r.ReadyCheck(nil) == nil)
	}

	// A missing EgressGatewayHA also keeps the current state.
	e = newEnv(t, nil)
	e.ops.ifaces["eth0"] = []netip.Addr{ip200}
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.ops.ifaces["eth0"], []netip.Addr{ip200}) || e.r.ReadyCheck(nil) != nil {
		t.Errorf("not found: eth0=%v ready=%v", e.ops.ifaces["eth0"], e.r.ReadyCheck(nil) == nil)
	}
}

func TestPeriodicGARP(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("a", "172.18.0.200", true))
	e.r.Config.GARPInterval = 3 * time.Second
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if got := e.r.requeue().RequeueAfter; got != 3*time.Second {
		t.Errorf("requeue = %v, want the shorter GARP interval", got)
	}
	e.now = e.now.Add(time.Second)
	_ = e.reconcile(t)
	if len(e.ops.announced) != 1 {
		t.Fatalf("announced %v before the GARP interval elapsed", e.ops.announced)
	}
	e.now = e.now.Add(3 * time.Second)
	_ = e.reconcile(t)
	if !slices.Equal(e.ops.announced, []netip.Addr{ip200, ip200}) {
		t.Fatalf("announced = %v, want a periodic GARP", e.ops.announced)
	}
}

func TestCleanupOnExit(t *testing.T) {
	notEgressNode := egwha("node2")
	notEgressNode.Spec.EgressNodeSelector.MatchLabels = map[string]string{"egress": "no"}
	activeNotEgressNode := egwha(node)
	activeNotEgressNode.Spec.EgressNodeSelector.MatchLabels = map[string]string{"egress": "no"}
	for name, tc := range map[string]struct {
		egw     *v1alpha1.EgressGatewayHA
		funcs   *interceptor.Funcs
		release bool
	}{
		"active node keeps":              {egw: egwha(node)},
		"standby egress node keeps":      {egw: egwha("node2")},
		"no longer egress node releases": {egw: notEgressNode, release: true},
		"missing EgressGatewayHA keeps":  {},
		"API error keeps": {egw: notEgressNode, funcs: &interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("connection refused")
			}}},
	} {
		t.Run(name, func(t *testing.T) {
			var objs []client.Object
			if tc.egw != nil {
				objs = append(objs, tc.egw)
			}
			e := newEnv(t, tc.funcs, objs...)
			e.ops.ifaces["eth0"] = []netip.Addr{ip200}
			_ = e.r.CleanupOnExit(context.Background(), e.c)
			if released := len(e.ops.ifaces["eth0"]) == 0; released != tc.release {
				t.Errorf("released = %v, want %v", released, tc.release)
			}
		})
	}
}

func TestRoleLogs(t *testing.T) {
	e := newEnv(t, nil, egwha("node2"), policy("a", "172.18.0.200", true))
	steps := []struct {
		name   string
		active string
		want   [][]string
	}{
		{"first sync as standby", "node2", [][]string{
			{`"msg"="synced with the API server"`, `"role"="standby"`, `"activeNode"="node2"`, `"egressNode"=true`},
			{`"msg"="no egress IPs held by this standby node"`},
		}},
		{"steady standby", "node2", nil},
		{"active node moves to another node", "node3", [][]string{
			{`"msg"="active node changed"`, `"role"="standby"`, `"activeNode"="node3"`, `"previousActiveNode"="node2"`},
		}},
		{"becomes active", node, [][]string{
			{`"msg"="role changed"`, `"role"="active"`, `"previousRole"="standby"`},
			{`"msg"="egress IPs checked"`, `"interface"="eth0"`, `"desired"=["172.18.0.200"]`, `"alreadyConfigured"=[]`,
				`"added"=["172.18.0.200"]`, `"egressIPs"=["172.18.0.200"]`, `"reason"="EgressIPsConfigured"`},
			{`"msg"="GatewayReady changed"`},
		}},
		{"steady active", node, nil},
		{"no active node elected", "", [][]string{
			{`"msg"="role changed"`, `"role"="standby"`, `"activeNode"=""`, `"previousRole"="active"`},
			{`"msg"="no active node elected yet, acting as standby"`},
			{`"msg"="released egress IPs held by this standby node"`, `"removed"=["eth0/172.18.0.200"]`},
		}},
	}
	for _, s := range steps {
		e.setActiveNode(t, s.active)
		if err := e.reconcile(t); err != nil {
			t.Fatal(err)
		}
		logs := e.logs
		if len(logs) != len(s.want) {
			t.Fatalf("%s: logs = %q", s.name, logs)
		}
		for i, subs := range s.want {
			e.logs = logs[i : i+1]
			if len(e.takeLogs(subs...)) != 1 {
				t.Errorf("%s: log %d = %q, want %q", s.name, i, logs[i], subs)
			}
		}
		e.logs = nil
	}
}

// After a restart the egress IPs and the status are kept, so nothing changes,
// but the role and the egress IPs found on the interface are still logged once.
func TestActiveNodeLogsAfterRestart(t *testing.T) {
	e := newEnv(t, nil, egwha(node), policy("a", "172.18.0.200", true), policy("b", "172.18.0.201", true))
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	e.r = &Reconciler{Client: e.c, Ops: e.ops, Status: e.status, Now: e.r.Now, Config: e.r.Config}
	e.logs = nil
	if err := e.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if e.status.applies != 1 {
		t.Errorf("status applied %d times, want 1", e.status.applies)
	}
	logs := e.logs
	for _, subs := range [][]string{
		{`"msg"="synced with the API server"`, `"role"="active"`, `"activeNode"="node1"`, `"egressNode"=true`},
		{`"msg"="egress IPs checked"`, `"alreadyConfigured"=["172.18.0.200" "172.18.0.201"]`, `"added"=[]`,
			`"egressIPs"=["172.18.0.200" "172.18.0.201"]`, `"reason"="EgressIPsConfigured"`},
		{`"msg"="GatewayReady unchanged since last run"`, `"status"="True"`},
	} {
		e.logs = logs
		if len(e.takeLogs(subs...)) != 1 {
			t.Errorf("missing log %q in %q", subs, logs)
		}
	}
	if len(logs) != 3 {
		t.Errorf("logs = %q", logs)
	}
}

// A node that does not match spec.egressNodeSelector stays a standby and
// releases egress IPs left on it. Once labelled, it can become the active node
// without restarting the agent.
func TestEgressNodeLogs(t *testing.T) {
	e := newEnv(t, nil, egwha("node2"), policy("a", "172.18.0.200", true))
	setLabels := func(l map[string]string) {
		t.Helper()
		n := &corev1.Node{}
		if err := e.c.Get(context.Background(), client.ObjectKey{Name: node}, n); err != nil {
			t.Fatal(err)
		}
		n.Labels = l
		if err := e.c.Update(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	setLabels(nil)
	e.ops.ifaces["eth0"] = []netip.Addr{ip200}

	steps := []struct {
		name   string
		labels map[string]string
		active string
		want   [][]string
	}{
		{"not an egress node", nil, "node2", [][]string{
			{`"msg"="synced with the API server"`, `"role"="standby"`, `"egressNode"=false`},
			{`"msg"="node is not an egress node: its labels do not match spec.egressNodeSelector`, `"egressNodeSelector"="egress=true"`},
			{`"msg"="released egress IPs held by this standby node"`, `"removed"=["eth0/172.18.0.200"]`},
		}},
		{"steady", nil, "node2", nil},
		{"labelled", map[string]string{"egress": "true"}, "node2", [][]string{
			{`"msg"="node is an egress node now: its labels match spec.egressNodeSelector"`},
		}},
		{"chosen as the active node", map[string]string{"egress": "true"}, node, [][]string{
			{`"msg"="role changed"`, `"role"="active"`, `"egressNode"=true`},
			{`"msg"="egress IPs checked"`, `"added"=["172.18.0.200"]`},
			{`"msg"="GatewayReady changed"`},
		}},
	}
	for _, s := range steps {
		setLabels(s.labels)
		e.setActiveNode(t, s.active)
		if err := e.reconcile(t); err != nil {
			t.Fatal(err)
		}
		logs := e.logs
		if len(logs) != len(s.want) {
			t.Fatalf("%s: logs = %q", s.name, logs)
		}
		for i, subs := range s.want {
			e.logs = logs[i : i+1]
			if len(e.takeLogs(subs...)) != 1 {
				t.Errorf("%s: log %d = %q, want %q", s.name, i, logs[i], subs)
			}
		}
		e.logs = nil
	}
	if !slices.Equal(e.ops.ifaces["eth0"], []netip.Addr{ip200}) {
		t.Errorf("eth0 = %v", e.ops.ifaces["eth0"])
	}
}
