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
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// Lab run L64 (1 + 3, worker concurrency 2): the step guard held workers r7snm and wrkrs back from the worker plan; a
// moment later the system-upgrade-controller move held wrkrs as well, because the controller ran on it (both use the
// label plan.upgrade.cattle.io/<plan>=disabled). 74 s later the guard let wrkrs go and removed the label: the plan
// took wrkrs with the controller on it, the drain left the controller's pod alone, and the reboot stopped it without
// an eviction. The first owner that lets go of a node must leave the label while the other still holds it.

const (
	l64Plan = "os-workers"
	l64W1   = "w1"
	l64W2   = "w2"
	l64W3   = "w3"
)

func l64Worker(name string, mutate ...func(*corev1.Node)) *corev1.Node {
	node := testutil.NewTestNode(name, false, func(n *corev1.Node) { n.Labels[corev1.LabelHostname] = name })
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	for _, m := range mutate {
		m(node)
	}
	return node
}

// l64HeldByBoth: the node carries the plan's disabled label, held by the step guard and by the controller move.
func l64HeldByBoth(planName string) func(*corev1.Node) {
	return func(n *corev1.Node) {
		n.Labels[upgradeapi.LabelPlanName(planName)] = c59Disabled
		n.Annotations[reconcilers.SpreadStepHoldAnnotation] = planName
		n.Annotations[reconcilers.UpgradeControllerHoldAnnotation] = planName
	}
}

// l64WorkerPlan is the worker plan with a worker concurrency of 2, as in L64.
func l64WorkerPlan(applying ...string) *upgradecattlev1.Plan {
	p := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: l64Plan}}
	p.Spec.Concurrency = 2
	p.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: plan.ControlPlaneLabel, Operator: metav1.LabelSelectorOpDoesNotExist,
	}}}
	p.Status.LatestHash = stepHash
	p.Status.Applying = applying
	return p
}

func l64Spreader(c client.Client) *reconcilers.Spreader {
	now := time.Date(2026, 12, 27, 14, 15, 36, 0, time.UTC)
	return &reconcilers.Spreader{Client: c, Deployments: []types.NamespacedName{agentKey}, Wait: 3 * time.Minute,
		Now: func() time.Time { return now }}
}

func l64Node(t *testing.T, c client.Client, name string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	return node
}

// The guard lets go of a node the controller move still holds: the label stays, so the plan does not take the node
// with the controller on it; only the guard's own mark changes to "released".
func TestTheStepGuardLeavesTheLabelOfANodeTheControllerMoveStillHolds(t *testing.T) {
	created := time.Date(2026, 12, 27, 13, 49, 0, 0, time.UTC)
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		testutil.NewTestNode(spreadCP1, true), l64Worker(l64W1), l64Worker(l64W2, l64HeldByBoth(l64Plan)), l64Worker(l64W3),
		l64WorkerPlan(l64W1),
		// cluster DNS: one replica on the control plane node, so no Deployment is at risk and the guard lets go.
		newAgentDeployment(dnsNamespace, dnsName, 2),
		newAgentPod(dnsNamespace, dnsName, "coredns-a", l64W1, created, true),
		newAgentPod(dnsNamespace, dnsName, "coredns-b", spreadCP1, created.Add(time.Second), true))
	spreader := l64Spreader(c)

	guard := spreader.GuardStep(context.Background(), l64WorkerPlan())
	node := l64Node(t, c, l64W2)
	if got := node.Labels[upgradeapi.LabelPlanName(l64Plan)]; got != c59Disabled {
		t.Fatalf("the controller move still holds w2: the disabled label stays, got %q", got)
	}
	if got := node.Annotations[reconcilers.SpreadStepHoldAnnotation]; got != l64Plan+"/released" {
		t.Errorf("the guard's own hold is let go: %q", got)
	}
	if got := node.Annotations[reconcilers.UpgradeControllerHoldAnnotation]; got != l64Plan {
		t.Errorf("the controller move's hold is not touched: %q", got)
	}
	if !guard.InProgress {
		t.Errorf("the plan is in progress while a node the guard held is not upgraded")
	}

	// The next pass does not count w2 into the step (it is held by somebody else now) and does not hold it again.
	guard = spreader.GuardStep(context.Background(), l64WorkerPlan())
	node = l64Node(t, c, l64W2)
	if node.Annotations[reconcilers.SpreadStepHoldAnnotation] != l64Plan+"/released" || node.Labels[upgradeapi.LabelPlanName(l64Plan)] != c59Disabled {
		t.Errorf("a second pass changes nothing: %v %v", node.Labels, node.Annotations)
	}
	if !guard.InProgress {
		t.Errorf("still in progress until w2 is upgraded")
	}
}

// A node held only by the guard is let go as before: the label goes.
func TestTheStepGuardStillRemovesTheLabelWhenNobodyElseHoldsTheNode(t *testing.T) {
	created := time.Date(2026, 12, 27, 13, 49, 0, 0, time.UTC)
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		testutil.NewTestNode(spreadCP1, true), l64Worker(l64W1), l64Worker(l64W2, func(n *corev1.Node) {
			n.Labels[upgradeapi.LabelPlanName(l64Plan)] = c59Disabled
			n.Annotations[reconcilers.SpreadStepHoldAnnotation] = l64Plan
		}),
		l64WorkerPlan(l64W1),
		newAgentDeployment(dnsNamespace, dnsName, 2),
		newAgentPod(dnsNamespace, dnsName, "coredns-a", l64W1, created, true),
		newAgentPod(dnsNamespace, dnsName, "coredns-b", spreadCP1, created.Add(time.Second), true))

	l64Spreader(c).GuardStep(context.Background(), l64WorkerPlan())
	node := l64Node(t, c, l64W2)
	if _, ok := node.Labels[upgradeapi.LabelPlanName(l64Plan)]; ok {
		t.Errorf("held by the guard alone: the label is removed when it lets go")
	}
	if node.Annotations[reconcilers.SpreadStepHoldAnnotation] != l64Plan+"/released" {
		t.Errorf("marked released: %v", node.Annotations)
	}
}

// The other order: the controller now runs elsewhere and the controller move lets go of its node, which the step
// guard still holds. The label stays for the guard; the controller move's annotations go.
func TestTheControllerMoveLeavesTheLabelOfANodeTheStepGuardStillHolds(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Annotations = map[string]string{}
	l64HeldByBoth(l58Plan)(cp1)
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Desired(), cp1, l58Node(l58CP2, true, true), l58Node(l58CP3, true, false),
		l58Controller("suc-b", l58CP2, false))
	rec := l58Reconciler(c, l58At)
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if _, ok := node.Annotations[reconcilers.UpgradeControllerHoldAnnotation]; ok {
		t.Errorf("the controller move's hold is undone: the controller runs on an upgraded node")
	}
	if got := node.Labels[upgradeapi.LabelPlanName(l58Plan)]; got != c59Disabled {
		t.Fatalf("the step guard still holds cp1: the disabled label stays, got %q", got)
	}
	if node.Annotations[reconcilers.SpreadStepHoldAnnotation] != l58Plan {
		t.Errorf("the guard's hold is not touched: %v", node.Annotations)
	}
}

// The whole move, with the guard's hold let go before: once the controller runs elsewhere the label goes and the
// node may be taken.
func TestTheControllerMoveRemovesTheLabelWhenTheGuardHasLetGo(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Annotations = map[string]string{}
	l64HeldByBoth(l58Plan)(cp1)
	cp1.Annotations[reconcilers.SpreadStepHoldAnnotation] = l58Plan + "/released"
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Desired(), cp1, l58Node(l58CP2, true, true), l58Node(l58CP3, true, false),
		l58Controller("suc-b", l58CP2, false))
	rec := l58Reconciler(c, l58At)
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if _, ok := node.Labels[upgradeapi.LabelPlanName(l58Plan)]; ok {
		t.Errorf("nobody holds cp1 any more: the label is removed")
	}
}

// Lab run L64 run B: the step guard held the worker the controller ran on before the controller move looked at it. The
// controller move took the label for somebody else's and did not hold the node; when the guard let go, the plan could
// take the node with the controller on it. The controller move now holds a node the guard holds as well.
func TestTheControllerMoveAlsoHoldsANodeTheStepGuardHolds(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	cp1.Annotations = map[string]string{reconcilers.SpreadStepHoldAnnotation: l58Plan}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), cp1, l58Node(l58CP2, true, false), l58Node(l58CP3, true, false),
		l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if !l58Held(node) {
		t.Fatalf("the node of the controller is held for the controller too: %v %v", node.Labels, node.Annotations)
	}
	if node.Annotations[reconcilers.SpreadStepHoldAnnotation] != l58Plan {
		t.Errorf("the guard's hold is not touched: %v", node.Annotations)
	}
}
