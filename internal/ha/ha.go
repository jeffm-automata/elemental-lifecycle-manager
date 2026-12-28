/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package ha holds what lets the Lifecycle Manager run as more than one replica: the controllers run in one replica
// at a time (leader election), the admission webhook in every replica, and a replica is ready, and gets webhook
// traffic from its Service, only once its webhook server answers.
//
// With a single replica the Release webhook has no endpoint while the node of that replica is down: in lab runs L68
// and L69 a worker whose Kubernetes was stopped took the webhook away for about 3 minutes, and every edit of the
// Release failed in that time. With two replicas on two nodes the other replica answers.
package ha

import (
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// LeaderElectionID is the name of the Lease that the replicas compete for. It is the scaffold's name and must not
// change: a replica of an earlier version that elects holds the same Lease.
const LeaderElectionID = "aeabae07.suse.com"

// GracefulShutdownTimeout is how long the controllers of a stopping leader are given to end their reconciles before
// the Lease is given up. The chart gives the pod 10 s after the end of its preStop hook; the Lease must be released
// within them, or the next replica waits the full lease duration (15 s) before it takes over.
const GracefulShutdownTimeout = 5 * time.Second

// LeaderElection sets the leader election of the manager. enabled comes from --leader-elect, which the chart sets.
//
// A leader steps down when it is stopped (LeaderElectionReleaseOnCancel), so that the replica that replaces it in a
// rollout takes over at once. This is safe because the process ends as soon as the manager returns (cmd/main.go does
// nothing after mgr.Start).
func LeaderElection(opts *ctrl.Options, enabled bool) {
	opts.LeaderElection = enabled
	opts.LeaderElectionID = LeaderElectionID
	if enabled {
		opts.LeaderElectionReleaseOnCancel = true
		timeout := GracefulShutdownTimeout
		opts.GracefulShutdownTimeout = &timeout
	}
}

// ReadyCheck is the readiness check of a replica. With the webhook on, a replica is ready only once its webhook
// server accepts TLS connections, so that the webhook Service sends no request to a replica that cannot answer it.
// It does not depend on leadership: every replica serves the webhook, and a replica that waits for the Lease must
// become ready, or a rollout (maxUnavailable 0) would never stop the old leader and never hand the Lease over.
//
// server is called only when the webhook is on: the manager's GetWebhookServer adds the server to the manager, and a
// webhook server started without its certificate (the chart mounts none with the webhook off) stops the manager.
func ReadyCheck(server func() webhook.Server, webhooksEnabled bool) healthz.Checker {
	if !webhooksEnabled || server == nil {
		return healthz.Ping
	}
	return server().StartedChecker()
}
