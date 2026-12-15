// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/spidernet-io/cilium-egressgateway-ha/pkg/k8s"
)

func TestLeaderLogger(t *testing.T) {
	key := client.ObjectKey{Namespace: "kube-system", Name: "egressgateway-ha-controller"}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("pod-a_1234")}}
	c := fake.NewClientBuilder().WithScheme(k8s.NewScheme()).WithObjects(lease).Build()

	var mu sync.Mutex
	var logs []string
	elected := make(chan struct{})
	l := &LeaderLogger{
		Reader: c, Lease: key, Identity: "pod-b", Elected: elected, Interval: 10 * time.Millisecond,
		Log: funcr.New(func(_, args string) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, args)
		}, funcr.Options{}),
	}
	done := make(chan error)
	go func() { done <- l.Start(context.Background()) }()

	waitLog := func(subs ...string) {
		t.Helper()
		for range 200 {
			mu.Lock()
			ok := slices.ContainsFunc(logs, func(s string) bool { return all(s, subs) })
			mu.Unlock()
			if ok {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("missing log %q in %q", subs, logs)
	}
	waitLog(`"msg"="not the leader, waiting for the lease"`, `"pod"="pod-b"`, `"leader"="pod-a"`)

	lease.Spec.HolderIdentity = ptr.To("pod-c_5678")
	if err := c.Update(context.Background(), lease); err != nil {
		t.Fatal(err)
	}
	waitLog(`"msg"="leader changed"`, `"leader"="pod-c"`)

	close(elected)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitLog(`"msg"="became the leader, start reconciling"`, `"pod"="pod-b"`)
	mu.Lock()
	defer mu.Unlock()
	if n := len(slices.DeleteFunc(slices.Clone(logs), func(s string) bool { return !strings.Contains(s, "leader") })); n != 3 {
		t.Errorf("logs = %q, want 3 lines", logs)
	}
}
