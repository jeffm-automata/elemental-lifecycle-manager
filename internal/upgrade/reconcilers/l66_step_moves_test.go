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

package reconcilers_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// Lab run L64 (1 + 3, worker concurrency 2): every worker was in the step of the worker plan. Before the step the guard
// evicted a replica of cluster DNS (and of the probes); the scheduler placed each replacement on another worker, so the
// Deployment was at risk again, and the guard moved it again a minute later: three rounds, 9 evictions that changed
// nothing, before it held a node back. One move that comes back into the step is enough to know.

// l66DNSOnW1 is the replica of cluster DNS that stays on w1 while the other is moved.
const l66DNSOnW1 = "coredns-a@w1"

// l66Scene is one control plane node and three workers, cluster DNS on w1 and w2, and the worker plan not created yet.
func l66Scene(t *testing.T) (client.Client, *reconcilers.Spreader, *time.Time) {
	t.Helper()
	created := time.Date(2026, 12, 27, 15, 41, 0, 0, time.UTC)
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		testutil.NewTestNode(spreadCP1, true), l64Worker(l64W1), l64Worker(l64W2), l64Worker(l64W3),
		newAgentDeployment(dnsNamespace, dnsName, 2),
		newAgentPod(dnsNamespace, dnsName, "coredns-a", l64W1, created, true),
		newAgentPod(dnsNamespace, dnsName, "coredns-b", l64W2, created.Add(time.Second), true))
	now := time.Date(2026, 12, 27, 16, 1, 51, 0, time.UTC)
	spreader := &reconcilers.Spreader{Client: c, Deployments: []types.NamespacedName{agentKey}, Wait: 3 * time.Minute,
		Now: func() time.Time { return now }}
	return c, spreader, &now
}

func l66DNSPods(t *testing.T, c client.Client) []string {
	t.Helper()
	pods := &corev1.PodList{}
	if err := c.List(context.Background(), pods, client.InNamespace(dnsNamespace)); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(pods.Items))
	for _, pod := range pods.Items {
		names = append(names, pod.Name+"@"+pod.Spec.NodeName)
	}
	slices.Sort(names)
	return names
}

func l66HeldByGuard(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	node := l64Node(t, c, name)
	return node.Labels[upgradeapi.LabelPlanName(l64Plan)] == c59Disabled && node.Annotations[reconcilers.SpreadStepHoldAnnotation] == l64Plan
}

func l66Replace(t *testing.T, c client.Client, oldName, newName, node string, at time.Time) {
	t.Helper()
	if oldName != "" {
		if err := c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: dnsNamespace, Name: oldName}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Create(context.Background(), newAgentPod(dnsNamespace, dnsName, newName, node, at, true)); err != nil {
		t.Fatal(err)
	}
}

// The replacement of the move is ready on w3, another worker of the step: the guard does not evict again, it holds a
// node back and lets the plan be created.
func TestTheStepGuardDoesNotMoveAgainAReplicaThatCameBackIntoTheStep(t *testing.T) {
	c, spreader, now := l66Scene(t)

	guard := spreader.GuardStep(context.Background(), l64WorkerPlan())
	if guard.Hold == nil {
		t.Fatalf("the first move holds the creation of the plan: %+v", guard)
	}
	if got := l66DNSPods(t, c); !slices.Equal(got, []string{l66DNSOnW1}) {
		t.Fatalf("the newest replica is evicted once: %v", got)
	}

	// The scheduler placed the replacement on w3, which the plan takes as well; it is ready. Later than the old
	// interval between two moves (1 minute) and within the wait (3 minutes).
	l66Replace(t, c, "", "coredns-c", l64W3, *now)
	*now = now.Add(70 * time.Second)
	guard = spreader.GuardStep(context.Background(), l64WorkerPlan())

	if got := l66DNSPods(t, c); !slices.Equal(got, []string{l66DNSOnW1, "coredns-c@w3"}) {
		t.Fatalf("no second eviction for a move that came back into the step: %v", got)
	}
	if guard.Hold != nil {
		t.Fatalf("the plan is not held for moves any more: %s", guard.Hold.Message)
	}
	if l66HeldByGuard(t, c, l64W1) == l66HeldByGuard(t, c, l64W3) {
		t.Errorf("exactly one of the nodes of the replicas (w1, w3) is held back: w1 %v, w3 %v",
			l66HeldByGuard(t, c, l64W1), l66HeldByGuard(t, c, l64W3))
	}
	if l66HeldByGuard(t, c, l64W2) {
		t.Errorf("w2 runs no replica and is not held")
	}
	if !strings.Contains(guard.Note, "is held back from this step of plan "+l64Plan) || !guard.InProgress {
		t.Errorf("the status names the held node: %+v", guard)
	}
}

// The count is per Deployment while it stays at risk: once a replica runs outside the step, a later risk of the same
// Deployment gets its one move again.
func TestTheStepGuardMovesAgainAfterTheDeploymentWasNotAtRisk(t *testing.T) {
	c, spreader, now := l66Scene(t)

	spreader.GuardStep(context.Background(), l64WorkerPlan())
	l66Replace(t, c, "", "coredns-c", spreadCP1, *now)
	*now = now.Add(10 * time.Second)
	if guard := spreader.GuardStep(context.Background(), l64WorkerPlan()); guard.Hold != nil || guard.Note != "" {
		t.Fatalf("a replica on the control plane node: nothing at risk, %+v", guard)
	}

	// Later the replica on the control plane node is replaced on w2: at risk again, and moved again.
	*now = now.Add(5 * time.Minute)
	l66Replace(t, c, "coredns-c", "coredns-d", l64W2, *now)
	*now = now.Add(10 * time.Second)
	guard := spreader.GuardStep(context.Background(), l64WorkerPlan())
	if got := l66DNSPods(t, c); !slices.Equal(got, []string{l66DNSOnW1}) {
		t.Fatalf("a new risk gets a new move: %v", got)
	}
	if guard.Hold == nil || !strings.Contains(guard.Hold.Message, "moving pod coredns-d off node w2") {
		t.Errorf("the creation is held while the replica moves: %+v", guard)
	}
}
