// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0

// Package agent configures egress IPs on the local node. It only executes the
// decision in EgressGatewayHA.spec.activeNode and never decides by itself.
package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/spidernet-io/cilium-egressgateway-ha/api/v1alpha1"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/iprange"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/k8s"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/metrics"
	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/netops"
)

const (
	FieldManager = "egressgateway-ha-agent"

	// SyncedAnnotation is patched on the local CiliumNode after egress IPs are
	// added, so that Cilium looks up the egress IPs again.
	SyncedAnnotation = "egressgateway-ha.spidernet.io/egress-ip-synced"
)

// NetOps is the subset of netops.Manager used by the agent.
type NetOps interface {
	List(iface string) ([]netip.Addr, error)
	ListAll() (map[string][]netip.Addr, error)
	Add(iface string, ip netip.Addr) error
	Del(iface string, ip netip.Addr) error
	Detect(ctx context.Context, iface string, ip netip.Addr) error
	Announce(iface string, ip netip.Addr) error
	FindInterface(ips []netip.Addr) (string, error)
}

// StatusWriter writes the fields of EgressGatewayHA status owned by the agent.
type StatusWriter interface {
	Apply(ctx context.Context, active *v1alpha1.ActiveNodeStatus, cond metav1.Condition) error
}

type Config struct {
	NodeName          string
	ActiveLabel       k8s.ActiveLabel
	ReconcileInterval time.Duration
	// GARPInterval re-announces configured egress IPs periodically; 0 disables it.
	GARPInterval time.Duration
}

type Reconciler struct {
	Client client.Client
	// Reader reads the local Node, which is not cached; defaults to Client.
	Reader client.Reader
	Ops    NetOps
	Status StatusWriter
	Config Config
	Now    func() time.Time

	synced   atomic.Bool
	lastGARP time.Time
	// detected is the last auto-detected interface, used to log changes.
	detected string

	// The fields below remember what was last logged, so that info logs are
	// only written when the state changes, including once after start.
	role       string
	activeNode string
	// egressNode is whether the node matches spec.egressNodeSelector, "" when not known yet.
	egressNode string
	// inEffect is the interface and egress IP state last logged on the active node,
	// empty when not known yet or when the node is a standby.
	inEffect      string
	gatewayLogged bool
	// standbyLogged is whether the egress IPs held as a standby were logged.
	standbyLogged bool
}

const (
	roleActive  = "active"
	roleStandby = "standby"
)

func (r *Reconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func singletonRequest() reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: v1alpha1.SingletonName}}
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{singletonRequest()}
	})
	// Reconcile once at start even if no object exists yet, so readiness is reported.
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &v1alpha1.EgressGatewayHA{}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("agent").
		Watches(&v1alpha1.EgressGatewayHA{}, enqueue, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&ciliumv2.CiliumEgressGatewayPolicy{}, enqueue, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Channel(start, enqueue)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

// ReadyCheck reports ready after the first successful read from the API server.
func (r *Reconciler) ReadyCheck(*http.Request) error {
	if !r.synced.Load() {
		return errors.New("not synced with the API server yet")
	}
	return nil
}

func (r *Reconciler) requeue() ctrl.Result {
	d := r.Config.ReconcileInterval
	if g := r.Config.GARPInterval; g > 0 && (d <= 0 || g < d) {
		d = g
	}
	return ctrl.Result{RequeueAfter: d}
}

// result returns the periodic requeue on success. On errors controller-runtime
// retries with backoff, and a non-zero result must not be returned together.
func (r *Reconciler) result(err error) (ctrl.Result, error) {
	if err != nil {
		return ctrl.Result{}, err
	}
	return r.requeue(), nil
}

// Reconcile converges the local egress IPs to the desired state. Any error
// reading from the API server leaves the interfaces untouched.
func (r *Reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	egw := &v1alpha1.EgressGatewayHA{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: v1alpha1.SingletonName}, egw); err != nil {
		if apierrors.IsNotFound(err) {
			// Without the object there is no decision to execute; keep the current state.
			r.synced.Store(true)
			log.Info("EgressGatewayHA not found, keeping egress IPs unchanged")
			return r.requeue(), nil
		}
		return ctrl.Result{}, err
	}
	policies := &ciliumv2.CiliumEgressGatewayPolicyList{}
	if err := r.Client.List(ctx, policies); err != nil {
		return ctrl.Result{}, err
	}
	r.synced.Store(true)
	egressNode, selector := r.checkEgressNode(ctx, egw)
	r.logRole(log, egw.Spec.ActiveNode, egressNode)
	r.logEgressNode(log, egressNode, selector)

	if egw.Spec.ActiveNode != r.Config.NodeName {
		log.V(1).Info("not the active node, releasing egress IPs", "activeNode", egw.Spec.ActiveNode)
		removed, err := r.releaseAll(ctx)
		r.updateIPMetric()
		switch {
		case len(removed) > 0:
			log.Info("released egress IPs held by this standby node", "removed", removed)
		case err == nil && !r.standbyLogged:
			log.Info("no egress IPs held by this standby node")
		}
		if err == nil {
			r.standbyLogged = true
		}
		return r.result(err)
	}

	allowed, err := iprange.Parse(egw.Spec.EgressIPs)
	if err != nil {
		log.Error(err, "invalid spec.egressIPs, keeping egress IPs unchanged")
		return r.requeue(), nil
	}
	desired := desiredIPs(ctx, r.Config.ActiveLabel, policies.Items, allowed)
	log.V(1).Info("reconciling as the active node", "desiredEgressIPs", desired)
	err = r.configure(ctx, egw, desired, allowed)
	r.updateIPMetric()
	return r.result(err)
}

// logRole logs the role of this node after the first sync and whenever the
// role or the active node changes.
func (r *Reconciler) logRole(log logr.Logger, activeNode, egressNode string) {
	role := roleStandby
	if activeNode == r.Config.NodeName {
		role = roleActive
	}
	first := r.role == ""
	if !first && role == r.role && activeNode == r.activeNode {
		return
	}
	kv := []any{"node", r.Config.NodeName, "role", role, "activeNode", activeNode}
	if egressNode != "" {
		kv = append(kv, "egressNode", egressNode == "true")
	}
	switch {
	case first:
		log.Info("synced with the API server", kv...)
	case role != r.role:
		log.Info("role changed", append(kv, "previousRole", r.role)...)
	default:
		log.Info("active node changed", append(kv, "previousActiveNode", r.activeNode)...)
	}
	if activeNode == "" {
		log.Info("no active node elected yet, acting as standby")
	}
	if first || role != r.role {
		r.inEffect, r.gatewayLogged, r.standbyLogged = "", false, false
	}
	r.role, r.activeNode = role, activeNode
}

// checkEgressNode returns whether the local node matches spec.egressNodeSelector
// ("true" or "false", or the last known value when the node cannot be read) and
// the selector. Only the controller uses the selector to choose the active
// node; a node that does not match stays a standby, but the agent keeps running
// to release egress IPs left on it.
func (r *Reconciler) checkEgressNode(ctx context.Context, egw *v1alpha1.EgressGatewayHA) (string, string) {
	sel, err := metav1.LabelSelectorAsSelector(&egw.Spec.EgressNodeSelector)
	if err != nil {
		return r.egressNode, ""
	}
	node := &corev1.Node{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: r.Config.NodeName}, node); err != nil && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).V(1).Info("unable to read the local node", "error", err.Error())
		return r.egressNode, sel.String()
	}
	if node.Name != "" && sel.Matches(labels.Set(node.Labels)) {
		return "true", sel.String()
	}
	return "false", sel.String()
}

// logEgressNode logs that the local node is not an egress node after the first
// sync, and whenever it starts or stops matching spec.egressNodeSelector.
func (r *Reconciler) logEgressNode(log logr.Logger, cur, selector string) {
	prev := r.egressNode
	if cur == prev || cur == "" {
		return
	}
	r.egressNode = cur
	switch {
	case cur == "false":
		log.Info("node is not an egress node: its labels do not match spec.egressNodeSelector, "+
			"it is never chosen as the active node", "node", r.Config.NodeName, "egressNodeSelector", selector)
	case prev != "":
		log.Info("node is an egress node now: its labels match spec.egressNodeSelector",
			"node", r.Config.NodeName, "egressNodeSelector", selector)
	}
}

// ipCheck is the result of configuring the egress IPs on the active node.
type ipCheck struct {
	desired, alreadyConfigured, added, removed []netip.Addr
	conflicts, failed                          []string
}

// logChecked logs the egress IPs checked on the active node when the result
// changes, including the first time after start.
func (r *Reconciler) logChecked(log logr.Logger, iface, ifaceDesc string, c ipCheck, configured []netip.Addr, reason string) {
	key := fmt.Sprintf("%s/%v/%v/%v/%v", iface, c.desired, configured, c.conflicts, c.failed)
	if key == r.inEffect && len(c.added) == 0 && len(c.removed) == 0 {
		return
	}
	r.inEffect = key
	log.Info("egress IPs checked", "interface", ifaceDesc, "desired", addrs(c.desired),
		"alreadyConfigured", addrs(c.alreadyConfigured), "added", addrs(c.added), "removed", addrs(c.removed),
		"conflicts", nonNil(c.conflicts), "failed", nonNil(c.failed), "egressIPs", addrs(configured), "reason", reason)
}

func addrs(ips []netip.Addr) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// desiredIPs returns the sorted, deduplicated egress IPs of managed policies
// that are allowed by spec.egressIPs.
func desiredIPs(ctx context.Context, active k8s.ActiveLabel, policies []ciliumv2.CiliumEgressGatewayPolicy, allowed iprange.List) []netip.Addr {
	var out []netip.Addr
	for i := range policies {
		p := &policies[i]
		if !active.IsManaged(p) || p.Spec.EgressGateway.EgressIP == "" {
			continue
		}
		ip, err := iprange.ParseIPv4(p.Spec.EgressGateway.EgressIP)
		if err != nil || !allowed.Contains(ip) {
			logf.FromContext(ctx).Info("ignoring egress IP not allowed by spec.egressIPs",
				"policy", p.Name, "egressIP", p.Spec.EgressGateway.EgressIP)
			continue
		}
		out = append(out, ip)
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// updateIPMetric reports the managed egress IPs currently on the interfaces.
func (r *Reconciler) updateIPMetric() {
	all, err := r.Ops.ListAll()
	if err != nil {
		return
	}
	metrics.AgentEgressIP.Reset()
	for iface, ips := range all {
		for _, ip := range ips {
			metrics.AgentEgressIP.WithLabelValues(iface, ip.String()).Set(1)
		}
	}
}

// releaseAll removes every managed egress IP from every interface and returns
// the removed ones as "interface/ip".
func (r *Reconciler) releaseAll(ctx context.Context) ([]string, error) {
	all, err := r.Ops.ListAll()
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for iface, ips := range all {
		for _, ip := range ips {
			if err := r.Ops.Del(iface, ip); err != nil {
				metrics.AgentIPOperationErrorsTotal.WithLabelValues(metrics.OpDel).Inc()
				errs = append(errs, err)
				continue
			}
			logf.FromContext(ctx).V(1).Info("removed egress IP", "interface", iface, "ip", ip)
			removed = append(removed, iface+"/"+ip.String())
		}
	}
	slices.Sort(removed)
	return removed, errors.Join(errs...)
}

// resolveInterface returns spec.interface, or detects it when empty, trying
// the desired egress IPs first and then the start of each allowed range.
func (r *Reconciler) resolveInterface(ctx context.Context, egw *v1alpha1.EgressGatewayHA, desired []netip.Addr, allowed iprange.List) (string, error) {
	if egw.Spec.Interface != "" {
		return egw.Spec.Interface, nil
	}
	ips := slices.Clone(desired)
	for _, rg := range allowed {
		ips = append(ips, rg.Start)
	}
	iface, err := r.Ops.FindInterface(ips)
	if err != nil {
		return "", err
	}
	if iface != r.detected {
		logf.FromContext(ctx).Info("detected egress interface", "interface", iface)
		r.detected = iface
	}
	return iface, nil
}

func (r *Reconciler) configure(ctx context.Context, egw *v1alpha1.EgressGatewayHA, desired []netip.Addr, allowed iprange.List) error {
	log := logf.FromContext(ctx)
	iface, err := r.resolveInterface(ctx, egw, desired, allowed)
	if errors.Is(err, netops.ErrInterfaceNotFound) {
		// Keep the current egress IPs: a detection failure must not cut egress traffic.
		cond := r.condition(egw, metav1.ConditionFalse, v1alpha1.ReasonInterfaceNotFound,
			fmt.Sprintf("interface not detected on %s: %v; set spec.interface", r.Config.NodeName, err))
		return r.writeStatus(ctx, egw, nil, false, cond)
	}
	if err != nil {
		return err
	}
	ifaceDesc := iface
	if egw.Spec.Interface == "" {
		ifaceDesc += " (auto-detected)"
	}

	// Remove managed IPs that are on another interface or no longer used.
	all, err := r.Ops.ListAll()
	if err != nil {
		return err
	}
	check := ipCheck{desired: desired}
	var errs []error
	for name, ips := range all {
		for _, ip := range ips {
			if name == iface && slices.Contains(desired, ip) {
				continue
			}
			if err := r.Ops.Del(name, ip); err != nil {
				metrics.AgentIPOperationErrorsTotal.WithLabelValues(metrics.OpDel).Inc()
				errs = append(errs, err)
				continue
			}
			log.V(1).Info("removed egress IP", "interface", name, "ip", ip)
			check.removed = append(check.removed, ip)
		}
	}
	slices.SortFunc(check.removed, netip.Addr.Compare)

	current, err := r.Ops.List(iface)
	if errors.Is(err, netops.ErrInterfaceNotFound) {
		cond := r.condition(egw, metav1.ConditionFalse, v1alpha1.ReasonInterfaceNotFound,
			fmt.Sprintf("interface %s not found on %s", iface, r.Config.NodeName))
		return errors.Join(append(errs, r.writeStatus(ctx, egw, nil, false, cond))...)
	}
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	var configured []netip.Addr
	var conflicts, failures []string
	added := false
	for _, ip := range desired {
		if slices.Contains(current, ip) {
			configured = append(configured, ip)
			check.alreadyConfigured = append(check.alreadyConfigured, ip)
			continue
		}
		if err := r.Ops.Detect(ctx, iface, ip); err != nil {
			if c, ok := errors.AsType[*netops.Conflict](err); ok {
				metrics.AgentConflictsTotal.WithLabelValues(ip.String()).Inc()
				conflicts = append(conflicts, c.Error()+", not added")
			} else {
				metrics.AgentIPOperationErrorsTotal.WithLabelValues(metrics.OpDetect).Inc()
				failures = append(failures, fmt.Sprintf("%s: %v", ip, err))
			}
			continue
		}
		if err := r.Ops.Add(iface, ip); err != nil {
			metrics.AgentIPOperationErrorsTotal.WithLabelValues(metrics.OpAdd).Inc()
			failures = append(failures, fmt.Sprintf("%s: %v", ip, err))
			continue
		}
		log.V(1).Info("added egress IP", "interface", iface, "ip", ip)
		check.added = append(check.added, ip)
		if err := r.Ops.Announce(iface, ip); err != nil {
			metrics.AgentGARPFailuresTotal.Inc()
			log.Error(err, "failed to send gratuitous ARP", "ip", ip)
		} else {
			log.V(1).Info("sent gratuitous ARP", "interface", iface, "ip", ip)
		}
		configured = append(configured, ip)
		added = true
	}

	now := r.now()
	if added {
		r.lastGARP = now
		if err := r.patchCiliumNode(ctx, now); err != nil {
			errs = append(errs, err)
		}
	} else if r.Config.GARPInterval > 0 && now.Sub(r.lastGARP) >= r.Config.GARPInterval {
		r.lastGARP = now
		for _, ip := range configured {
			if err := r.Ops.Announce(iface, ip); err != nil {
				metrics.AgentGARPFailuresTotal.Inc()
				log.Error(err, "failed to send gratuitous ARP", "ip", ip)
			} else {
				log.V(1).Info("sent periodic gratuitous ARP", "interface", iface, "ip", ip)
			}
		}
	}

	var cond metav1.Condition
	switch {
	case len(conflicts) > 0:
		cond = r.condition(egw, metav1.ConditionFalse, v1alpha1.ReasonEgressIPConflict, strings.Join(conflicts, "; "))
	case len(failures) > 0:
		cond = r.condition(egw, metav1.ConditionFalse, v1alpha1.ReasonConfigureFailed, strings.Join(failures, "; "))
	case len(desired) == 0:
		cond = r.condition(egw, metav1.ConditionTrue, v1alpha1.ReasonNoManagedPolicy,
			fmt.Sprintf("no managed CiliumEgressGatewayPolicy uses an egress IP, nothing to configure on %s of %s", ifaceDesc, r.Config.NodeName))
	default:
		cond = r.condition(egw, metav1.ConditionTrue, v1alpha1.ReasonEgressIPsConfigured,
			fmt.Sprintf("%d egress IP(s) configured on %s of %s", len(configured), ifaceDesc, r.Config.NodeName))
	}
	check.conflicts, check.failed = conflicts, failures
	r.logChecked(log, iface, ifaceDesc, check, configured, cond.Reason)
	ready := len(conflicts) == 0 && len(failures) == 0
	errs = append(errs, r.writeStatus(ctx, egw, configured, ready, cond))
	return errors.Join(errs...)
}

func (r *Reconciler) condition(egw *v1alpha1.EgressGatewayHA, status metav1.ConditionStatus, reason, msg string) metav1.Condition {
	c := metav1.Condition{
		Type:               v1alpha1.ConditionGatewayReady,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: egw.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	}
	if old := meta.FindStatusCondition(egw.Status.Conditions, c.Type); old != nil && old.Status == status {
		c.LastTransitionTime = old.LastTransitionTime
	}
	return c
}

// writeStatus applies status.activeNode and the GatewayReady condition when they changed.
func (r *Reconciler) writeStatus(ctx context.Context, egw *v1alpha1.EgressGatewayHA, ips []netip.Addr, ready bool, cond metav1.Condition) error {
	active := &v1alpha1.ActiveNodeStatus{Name: r.Config.NodeName, Ready: ready}
	for _, ip := range ips {
		active.EgressIPs = append(active.EgressIPs, ip.String())
	}
	old := meta.FindStatusCondition(egw.Status.Conditions, cond.Type)
	changed := old == nil || old.Status != cond.Status || old.Reason != cond.Reason || old.Message != cond.Message
	if changed || !r.gatewayLogged {
		msg := "GatewayReady changed"
		if !changed {
			// Logged once after start, as the status is usually unchanged after a restart.
			msg = "GatewayReady unchanged since last run"
		}
		logf.FromContext(ctx).Info(msg, "status", cond.Status, "reason", cond.Reason,
			"message", cond.Message, "egressIPs", active.EgressIPs)
		r.gatewayLogged = true
	}
	if !changed && old.ObservedGeneration == cond.ObservedGeneration && activeEqual(egw.Status.ActiveNode, active) {
		return nil
	}
	return r.Status.Apply(ctx, active, cond)
}

func activeEqual(a, b *v1alpha1.ActiveNodeStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name && a.Ready == b.Ready && slices.Equal(a.EgressIPs, b.EgressIPs)
}

func (r *Reconciler) patchCiliumNode(ctx context.Context, now time.Time) error {
	cn := &ciliumv2.CiliumNode{ObjectMeta: metav1.ObjectMeta{Name: r.Config.NodeName}}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, SyncedAnnotation, now.UTC().Format(time.RFC3339Nano))
	if err := r.Client.Patch(ctx, cn, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		return fmt.Errorf("patch CiliumNode %s: %w", r.Config.NodeName, err)
	}
	return nil
}

// CleanupOnExit removes the egress IPs on shutdown only when the node is no
// longer an egress node, which is when the DaemonSet removes the agent. This also
// applies to the active node: the controller switches away from it anyway, and
// no agent would be left to remove the IP, which would block the new active
// node with a DAD conflict. Otherwise, and on any read error, the egress IPs
// are kept so that agent restarts do not affect traffic.
func (r *Reconciler) CleanupOnExit(ctx context.Context, reader client.Reader) error {
	egw := &v1alpha1.EgressGatewayHA{}
	if err := reader.Get(ctx, client.ObjectKey{Name: v1alpha1.SingletonName}, egw); err != nil {
		return client.IgnoreNotFound(err)
	}
	node := &corev1.Node{}
	if err := reader.Get(ctx, client.ObjectKey{Name: r.Config.NodeName}, node); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	sel, err := metav1.LabelSelectorAsSelector(&egw.Spec.EgressNodeSelector)
	if err != nil {
		return err
	}
	if node.Name != "" && sel.Matches(labels.Set(node.Labels)) {
		return nil
	}
	removed, err := r.releaseAll(ctx)
	if len(removed) > 0 {
		logf.FromContext(ctx).Info("released egress IPs on exit, the node is not an egress node", "removed", removed)
	}
	return err
}

// ClientStatusWriter applies status with Server-Side Apply using FieldManager.
type ClientStatusWriter struct {
	Client client.Client
}

func (w *ClientStatusWriter) Apply(ctx context.Context, active *v1alpha1.ActiveNodeStatus, cond metav1.Condition) error {
	ips := make([]any, 0, len(active.EgressIPs))
	for _, ip := range active.EgressIPs {
		ips = append(ips, ip)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "EgressGatewayHA",
		"metadata":   map[string]any{"name": v1alpha1.SingletonName},
		"status": map[string]any{
			"activeNode": map[string]any{"name": active.Name, "egressIPs": ips, "ready": active.Ready},
			"conditions": []any{map[string]any{
				"type":               cond.Type,
				"status":             string(cond.Status),
				"reason":             cond.Reason,
				"message":            cond.Message,
				"observedGeneration": cond.ObservedGeneration,
				"lastTransitionTime": cond.LastTransitionTime.UTC().Format(time.RFC3339),
			}},
		},
	}}
	return w.Client.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(u),
		client.FieldOwner(FieldManager), client.ForceOwnership)
}
