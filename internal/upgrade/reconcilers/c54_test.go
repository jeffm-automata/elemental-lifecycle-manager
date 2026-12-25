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

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const c54Kubelet = "v1.37.2+rke2r1"

// C54, L29's shape: on 3 + 1 the only worker is cordoned and not drained. With the handoff its plan evicts Rancher's
// cluster agent first; the control plane plans drain as before and get no selector.
func TestTheOnlyWorkerHandsTheAgentOffBeforeItsReboot(t *testing.T) {
	ctx := context.Background()
	ready := []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	cp := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{plan.ControlPlaneLabel: labelTrue}},
			Status: corev1.NodeStatus{Conditions: ready, NodeInfo: corev1.NodeSystemInfo{KubeletVersion: c54Kubelet}}}
	}
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: spreadWorker}, Status: corev1.NodeStatus{Conditions: ready, NodeInfo: corev1.NodeSystemInfo{KubeletVersion: c54Kubelet}}}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), cp("cp1"), cp("cp2"), cp("cp3"), worker)

	config := testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:16.1", "16.1"))
	config.OS.DrainOpts.ControlPlane, config.OS.DrainOpts.Worker = true, false
	config.AgentHandoff, _ = plan.ParseHandoffSelector("")

	var seen []*upgradecattlev1.Plan
	recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
		seen = append(seen, desired)
		return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete}}, nil
	}}
	if _, err := reconcilers.NewOSReconciler(c, recorder).Reconcile(ctx, config); err != nil {
		t.Fatal(err)
	}

	var handedOff, drained int
	for _, p := range seen {
		switch {
		case plan.IsAgentHandoff(p):
			handedOff++
			if p.Spec.Drain.PodSelector.MatchLabels["app"] != "cattle-cluster-agent" || p.Spec.NodeSelector.MatchExpressions[0].Operator == metav1.LabelSelectorOpExists {
				t.Errorf("%s: only the worker plan hands off, and only the agent: %+v", p.Name, p.Spec)
			}
		case p.Spec.Drain != nil:
			drained++
			if p.Spec.Drain.PodSelector != nil {
				t.Errorf("%s: a drained node is drained whole: %+v", p.Name, p.Spec.Drain)
			}
		}
	}
	if handedOff != 1 || drained != 1 {
		t.Errorf("plans: %d hand the agent off (want the worker's), %d drain (want the control plane's)", handedOff, drained)
	}

	// Switched off: the worker is cordoned only, as before.
	seen = nil
	config.AgentHandoff = nil
	c2 := testutil.NewFakeClient(testutil.NewTestScheme(), cp("cp1"), cp("cp2"), cp("cp3"), worker.DeepCopy())
	if _, err := reconcilers.NewOSReconciler(c2, recorder).Reconcile(ctx, config); err != nil {
		t.Fatal(err)
	}
	for _, p := range seen {
		if plan.IsAgentHandoff(p) || (p.Spec.Drain != nil && p.Spec.Drain.PodSelector != nil) {
			t.Errorf("%s: no handoff without a selector: %+v", p.Name, p.Spec)
		}
	}
}

// C54: the checks before the first Release ask the nodes with the probe of the operating system phase; the phase then
// finds the answers and asks no second time.
func TestAskNodesSharesOneProbeWithTheOperatingSystemPhase(t *testing.T) {
	ctx := context.Background()
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false))
	nn := s.config.ReleaseNamespacedName

	answers, missing, timedOut, err := s.reconciler.AskNodes(ctx, nn, s.config.ReleaseVersion, []corev1.Node{*probeNode("cp1", true), *probeNode("worker1", false)})
	if err != nil || len(answers) != 0 || len(missing) != 2 || timedOut {
		t.Fatalf("first ask: %v %v %v %v", answers, missing, timedOut, err)
	}
	probe := s.plans(t)[plan.NodeProbeName(s.config.ReleaseVersion)]
	if probe == nil || probe.Spec.Cordon || probe.Spec.Drain != nil {
		t.Fatalf("the probe plan must exist and neither cordon nor drain: %+v", probe)
	}

	marker := `{"osImage":"` + probeOSImage + `","source":"marker","releaseManifest":"registry.example.com/rke2-manifest:0.9.0"}`
	for _, n := range []string{spreadCP1, spreadWorker} {
		if err = s.client.Create(ctx, probePod(n, marker)); err != nil {
			t.Fatal(err)
		}
	}
	answers, missing, _, err = s.reconciler.AskNodes(ctx, nn, s.config.ReleaseVersion, []corev1.Node{*probeNode("cp1", true), *probeNode("worker1", false)})
	if err != nil || len(missing) != 0 || answers["cp1"].ReleaseManifest != "registry.example.com/rke2-manifest:0.9.0" {
		t.Fatalf("second ask: %+v %v %v", answers, missing, err)
	}

	// The pods are gone (a finished job's pods are removed); the phase reads the kept answers and visits no node.
	for _, n := range []string{spreadCP1, spreadWorker} {
		_ = s.client.Delete(ctx, probePod(n, marker))
	}
	status, err := s.reconciler.Reconcile(ctx, s.config)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != lifecyclev1alpha1.UpgradeSucceeded && status.State != lifecyclev1alpha1.PlanComplete {
		t.Errorf("both nodes run the release's image: the phase must end without a visit, got %+v", status)
	}
	if len(s.seen) != 0 {
		t.Errorf("no upgrade plan may be handed to SUC, got %d", len(s.seen))
	}

	noProbe := reconcilers.NewOSReconciler(s.client, nil)
	_, missing, timedOut, err = noProbe.AskNodes(ctx, nn, s.config.ReleaseVersion, []corev1.Node{*probeNode("cp1", true)})
	if err != nil || len(missing) != 1 || !timedOut {
		t.Errorf("without a probe image nothing is asked: %v %v %v", missing, timedOut, err)
	}
}
