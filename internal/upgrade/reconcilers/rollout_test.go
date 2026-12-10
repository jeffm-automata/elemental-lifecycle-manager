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

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// The plans that both node phases hand to the system-upgrade-controller carry the rollout options of the Release.
func TestNodePlansCarryTheRolloutOptions(t *testing.T) {
	ctx := context.Background()
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "cp1", Labels: map[string]string{plan.ControlPlaneLabel: "true"}}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.37.1+rke2r1"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "cp2", Labels: map[string]string{plan.ControlPlaneLabel: "true"}}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.37.1+rke2r1"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "worker1"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.37.1+rke2r1"}}},
	}
	// The only worker is upgraded when the control plane nodes are ready and schedulable (two control plane nodes and
	// a worker plan that takes every worker), so the nodes of this test say that they are ready.
	for _, node := range nodes {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), nodes[0], nodes[1], nodes[2])

	config := testutil.NewTestConfig(
		testutil.WithOS("registry.example.com/os:16.1", "16.1"),
		testutil.WithKubernetes("registry.example.com/rke2:v1.37.2", "v1.37.2+rke2r1"))
	for _, opts := range []*upgrade.DrainOpts{config.OS.DrainOpts, config.Kubernetes.DrainOpts} {
		opts.ControlPlane, opts.Worker = true, true
	}
	config.DrainTimeout, config.ControlPlaneConcurrency, config.RetryRequest = 5*time.Minute, 2, "again"

	var seen []*upgradecattlev1.Plan
	recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
		seen = append(seen, desired)
		return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete}}, nil
	}}

	if _, err := reconcilers.NewOSReconciler(c, recorder).Reconcile(ctx, config); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcilers.NewKubernetesReconciler(c, recorder, testutil.NewMockPackagedComponentsHandler()).Reconcile(ctx, config); err != nil {
		t.Fatal(err)
	}
	// The Kubernetes phase does not get to its worker plan here: the nodes of this test never report the new version.
	if len(seen) != 3 {
		t.Fatalf("expected both plans of the OS phase and the control plane plan of the Kubernetes phase, got %d", len(seen))
	}

	kinds := map[bool]int{}
	defer func() {
		if kinds[true] != 2 || kinds[false] != 1 {
			t.Errorf("plans seen by kind (control plane: true): %v", kinds)
		}
	}()

	for _, p := range seen {
		controlPlane := p.Spec.NodeSelector.MatchExpressions[0].Operator == metav1.LabelSelectorOpExists
		kinds[controlPlane]++
		if p.Spec.Drain == nil || p.Spec.Drain.Timeout.String() != "300s" {
			t.Errorf("%s: drain %+v, want a timeout of 300s", p.Name, p.Spec.Drain)
		}
		if p.Annotations[plan.RetryRequestAnnotation] != "again" {
			t.Errorf("%s: retry request not recorded: %v", p.Name, p.Annotations)
		}
		if want := map[bool]int64{true: 2, false: 1}[controlPlane]; p.Spec.Concurrency != want {
			t.Errorf("%s: concurrency %d, want %d", p.Name, p.Spec.Concurrency, want)
		}
	}
}
