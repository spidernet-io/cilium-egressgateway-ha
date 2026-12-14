// Copyright 2026 Authors of spidernet-io
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaderLogger logs whether this replica is the leader. Until it is elected, it
// logs the current holder of the leader election Lease, and again whenever the
// holder changes. It runs on every replica, independently of leader election.
type LeaderLogger struct {
	Reader client.Reader
	Log    logr.Logger
	// Lease is the leader election Lease.
	Lease client.ObjectKey
	// Identity is the name of this pod, the prefix of the Lease holder identity.
	Identity string
	// Elected is closed when this replica is elected, see manager.Elected().
	Elected  <-chan struct{}
	Interval time.Duration
}

func (l *LeaderLogger) NeedLeaderElection() bool { return false }

func (l *LeaderLogger) Start(ctx context.Context) error {
	tick := time.NewTicker(l.Interval)
	defer tick.Stop()
	logged := false
	last := ""
	for {
		select {
		case <-l.Elected:
			l.Log.Info("became the leader, start reconciling", "pod", l.Identity)
			return nil
		default:
		}
		if holder, err := l.holder(ctx); err != nil {
			l.Log.V(1).Info("unable to read the leader election Lease", "lease", l.Lease, "error", err.Error())
		} else if holder != l.Identity && (!logged || holder != last) {
			if !logged {
				l.Log.Info("not the leader, waiting for the lease", "pod", l.Identity, "leader", orNone(holder))
			} else {
				l.Log.Info("leader changed", "pod", l.Identity, "leader", orNone(holder))
			}
			logged, last = true, holder
		}
		select {
		case <-ctx.Done():
			return nil
		case <-l.Elected:
		case <-tick.C:
		}
	}
}

// holder returns the pod name of the Lease holder, "" when nobody holds it.
func (l *LeaderLogger) holder(ctx context.Context) (string, error) {
	lease := &coordinationv1.Lease{}
	if err := l.Reader.Get(ctx, l.Lease, lease); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if lease.Spec.HolderIdentity == nil {
		return "", nil
	}
	// controller-runtime uses "<hostname>_<uuid>" as the identity.
	pod, _, _ := strings.Cut(*lease.Spec.HolderIdentity, "_")
	return pod, nil
}
