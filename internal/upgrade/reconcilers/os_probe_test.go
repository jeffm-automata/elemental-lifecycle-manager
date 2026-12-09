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
	"strings"
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	probeOSImage  = "registry.example.com/os:16.1-79.18"
	probeLCMImage = "registry.example.com/elemental-lifecycle-manager:0.3.1-e3p.10"
)

func probeNode(name string, controlPlane bool) *corev1.Node {
	labels := map[string]string{corev1.LabelHostname: name}
	if controlPlane {
		labels[plan.ControlPlaneLabel] = "true"
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.37.2+rke2r1"}}}
}

// probePod is the pod of the probe job on a node, finished, with the node's answer as its termination message.
func probePod(node, message string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "apply-probe-on-" + node, Namespace: plan.Namespace,
			Labels: map[string]string{upgradeapi.LabelPlan: plan.NodeProbeName("v1.0.0")}},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "upgrade", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: message}}}}},
	}
}

func onImage(image string) string {
	return `{"osImage":"` + image + `","source":"marker"}`
}

type probeSetup struct {
	client     client.Client
	reconciler *reconcilers.OSReconciler
	config     *upgrade.Config
	seen       []*upgradecattlev1.Plan
	now        time.Time
}

func newProbeSetup(objects ...client.Object) *probeSetup {
	s := &probeSetup{now: time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)}
	s.client = testutil.NewFakeClient(testutil.NewTestScheme(), objects...)
	s.config = testutil.NewTestConfig(testutil.WithOS(probeOSImage, "16.1-79.18"), testutil.WithKubernetes("registry.example.com/rke2", "v1.37.2+rke2r1"))
	recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
		s.seen = append(s.seen, desired)
		return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: "applying"}}, nil
	}}
	s.reconciler = reconcilers.NewOSReconciler(s.client, recorder)
	s.reconciler.ProbeImage = probeLCMImage
	s.reconciler.Now = func() time.Time { return s.now }
	return s
}

func (s *probeSetup) plans(t *testing.T) map[string]*upgradecattlev1.Plan {
	t.Helper()

	list := &upgradecattlev1.PlanList{}
	if err := s.client.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	out := map[string]*upgradecattlev1.Plan{}
	for i := range list.Items {
		out[list.Items[i].Name] = &list.Items[i]
	}
	return out
}

func excluded(p *upgradecattlev1.Plan) []string {
	for _, expr := range p.Spec.NodeSelector.MatchExpressions {
		if expr.Key == corev1.LabelHostname && expr.Operator == metav1.LabelSelectorOpNotIn {
			return expr.Values
		}
	}
	return nil
}

// A cluster created from the node image of the release: the Release of that version must end without a visit to any node.
func TestNoNodeIsVisitedWhenAllRunTheOperatingSystemOfTheRelease(t *testing.T) {
	ctx := context.Background()
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false))

	// First look: nobody has been asked yet. The probe plan is created; it neither cordons nor drains.
	status, err := s.reconciler.Reconcile(ctx, s.config)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "0 of 2 have answered") {
		t.Fatalf("expected to wait for the answers, got %+v", status)
	}
	probe := s.plans(t)[plan.NodeProbeName("v1.0.0")]
	if probe == nil || len(s.plans(t)) != 1 {
		t.Fatalf("only the probe plan must exist, got %v", s.plans(t))
	}
	if probe.Spec.Cordon || probe.Spec.Drain != nil || probe.Spec.Upgrade.Image != probeLCMImage ||
		strings.Join(probe.Spec.Upgrade.Command, " ") != "/manager probe-node" || probe.Spec.Concurrency < 2 {
		t.Errorf("the probe plan must not cordon or drain and must run the Lifecycle Manager's own image: %+v", probe.Spec)
	}

	// One node has answered.
	if err = s.client.Create(ctx, probePod("cp1", onImage(probeOSImage))); err != nil {
		t.Fatal(err)
	}
	if status, _ = s.reconciler.Reconcile(ctx, s.config); !strings.Contains(status.Message, "1 of 2 have answered") {
		t.Fatalf("got %+v", status)
	}

	// Both have: nothing to do.
	if err = s.client.Create(ctx, probePod("worker1", onImage("oci://"+probeOSImage))); err != nil {
		t.Fatal(err)
	}
	status, err = s.reconciler.Reconcile(ctx, s.config)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != lifecyclev1alpha1.UpgradeSucceeded ||
		status.Message != "All 2 nodes already run the operating system of the release ("+probeOSImage+"): no node was cordoned or visited by an upgrade job" {
		t.Fatalf("got %+v", status)
	}
	if len(s.plans(t)) != 0 || len(s.seen) != 0 {
		t.Fatalf("no upgrade plan, no pre-pull plan, and the probe plan removed; got %v, handed to SUC: %d", s.plans(t), len(s.seen))
	}

	// The pods of the probe are gone later, and the phase is reconciled again while the charts are upgraded:
	// the answers were kept, and still nothing is created.
	for _, node := range []string{"cp1", "worker1"} {
		if err = s.client.Delete(ctx, probePod(node, "")); err != nil {
			t.Fatal(err)
		}
	}
	status, err = s.reconciler.Reconcile(ctx, s.config)
	if err != nil || status.State != lifecyclev1alpha1.UpgradeSucceeded || len(s.plans(t)) != 0 {
		t.Fatalf("a later look must find the same without asking again: %+v %v %v", status, err, s.plans(t))
	}
}

// A real upgrade with one node that is on the release already (a machine made from the new node image): it gets no job.
func TestOnlyTheNodesThatNeedItAreUpgraded(t *testing.T) {
	ctx := context.Background()
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false), probeNode("worker2", false),
		probePod("cp1", onImage("registry.example.com/os:16.1-70.1")), probePod("worker1", onImage(probeOSImage)),
		probePod("worker2", `{"error":"etc/elemental/release.yaml can not be read"}`))

	if _, err := s.reconciler.Reconcile(ctx, s.config); err != nil {
		t.Fatal(err)
	}
	if len(s.seen) == 0 {
		t.Fatal("the upgrade plans must be handed to SUC")
	}
	for _, p := range s.seen {
		if got := excluded(p); len(got) != 1 || got[0] != "worker1" {
			t.Errorf("%s: only worker1 runs the image of the release and is left out, got %v", p.Name, got)
		}
	}
	prePull := false
	for name, p := range s.plans(t) {
		if plan.IsOSPrePull(name) {
			prePull = true
			if got := excluded(p); len(got) != 1 || got[0] != "worker1" {
				t.Errorf("the pre-pull plan must leave worker1 out as well, got %v", got)
			}
		}
	}
	if !prePull {
		t.Error("the image is still pulled in advance on the nodes that are upgraded")
	}
}

// Nodes that do not answer in time are upgraded as before the probe existed.
func TestNodesThatDoNotAnswerAreUpgradedAsBefore(t *testing.T) {
	ctx := context.Background()
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false))

	if status, _ := s.reconciler.Reconcile(ctx, s.config); status.State != lifecyclev1alpha1.UpgradeInProgress || len(s.seen) != 0 {
		t.Fatalf("expected to wait first, got %+v", status)
	}

	s.now = s.now.Add(reconcilers.DefaultProbeTimeout + time.Second)
	if _, err := s.reconciler.Reconcile(ctx, s.config); err != nil {
		t.Fatal(err)
	}
	if len(s.seen) == 0 {
		t.Fatal("after the timeout the upgrade plans must be created")
	}
	for _, p := range s.seen {
		if got := excluded(p); got != nil {
			t.Errorf("%s: no node has answered, none may be left out: %v", p.Name, got)
		}
	}
}

// Without the image of the Lifecycle Manager (chart value nodeProbe.enabled off) nothing is asked.
func TestWithoutTheProbeEveryNodeIsVisitedAsBefore(t *testing.T) {
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false))
	s.reconciler.ProbeImage = ""

	if _, err := s.reconciler.Reconcile(context.Background(), s.config); err != nil {
		t.Fatal(err)
	}
	if len(s.seen) == 0 || s.plans(t)[plan.NodeProbeName("v1.0.0")] != nil {
		t.Fatalf("the upgrade plans at once, and no probe plan: seen %d, plans %v", len(s.seen), s.plans(t))
	}
}

// The upgrade plans exist: the decision was taken when they were made. A node that joins later is theirs.
func TestNothingIsAskedOnceTheUpgradePlansExist(t *testing.T) {
	existing := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: plan.OSPlanName("16.1-79.18", true), Namespace: plan.Namespace}}
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false), existing)

	if _, err := s.reconciler.Reconcile(context.Background(), s.config); err != nil {
		t.Fatal(err)
	}
	if len(s.seen) == 0 || s.plans(t)[plan.NodeProbeName("v1.0.0")] != nil {
		t.Fatalf("no probe plan beside existing upgrade plans: seen %d, plans %v", len(s.seen), s.plans(t))
	}
}

// After an upgrade the plans do not stay. A machine that joins later is asked what it runs: one that is on the
// release is not visited (RUN-B, finding 5: every new machine was cordoned and drained by the standing plan), one
// that is behind gets plans that select nobody else.
func TestAfterAnUpgradeNewMachinesAreAskedNotVisited(t *testing.T) {
	ctx := context.Background()
	old := "registry.example.com/os:16.1-70.1"
	s := newProbeSetup(probeNode("cp1", true), probeNode("worker1", false),
		probePod("cp1", onImage(old)), probePod("worker1", onImage(old)))

	// The upgrade: both nodes are behind, the plans are made and SUC completes them.
	complete := true
	recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
		s.seen = append(s.seen, desired)
		if err := s.client.Create(ctx, desired.DeepCopy()); client.IgnoreAlreadyExists(err) != nil {
			return nil, err
		}
		state := lifecyclev1alpha1.UpgradeInProgress
		if complete {
			state = lifecyclev1alpha1.PlanComplete
		}
		return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: state, Message: "Plan " + desired.Name + " is currently applying on: [worker2]"}}, nil
	}}
	rec := reconcilers.NewOSReconciler(s.client, recorder)
	rec.ProbeImage, rec.Now = probeLCMImage, s.reconciler.Now

	status, err := rec.Reconcile(ctx, s.config)
	if err != nil || status.State != lifecyclev1alpha1.UpgradeSucceeded {
		t.Fatalf("the upgrade of both nodes: %+v %v", status, err)
	}
	if left := s.plans(t); len(left) != 0 {
		t.Fatalf("no plan stays after the phase has succeeded, got %v", left)
	}

	// Later looks at the same cluster create nothing: the nodes are known to be on the release now.
	s.seen = nil
	if status, err = rec.Reconcile(ctx, s.config); err != nil || status.State != lifecyclev1alpha1.UpgradeSucceeded || len(s.seen) != 0 || len(s.plans(t)) != 0 {
		t.Fatalf("a later look: %+v %v, handed to SUC %d, plans %v", status, err, len(s.seen), s.plans(t))
	}
	// ... and the phase does not claim that nobody was visited (RUN-D, finding 9).
	if !strings.Contains(status.Message, "All 2 nodes run the operating system of the release") || !strings.Contains(status.Message, "each was upgraded to it by an upgrade job") ||
		strings.Contains(status.Message, "already") {
		t.Errorf("after an upgrade that visited every node: %q", status.Message)
	}

	// A machine joins from the node image of the release. It is asked, by a plan that does not cordon ...
	if err = s.client.Create(ctx, probeNode("worker2", false)); err != nil {
		t.Fatal(err)
	}
	status, _ = rec.Reconcile(ctx, s.config)
	if status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "2 of 3 have answered") || len(s.seen) != 0 {
		t.Fatalf("the new machine is asked first: %+v, handed to SUC %d", status, len(s.seen))
	}
	if probe := s.plans(t)[plan.NodeProbeName("v1.0.0")]; probe == nil || probe.Spec.Cordon || probe.Spec.Drain != nil || len(s.plans(t)) != 1 {
		t.Fatalf("only the probe plan, which neither cordons nor drains: %v", s.plans(t))
	}

	// ... it is on the release: nothing else happens to it.
	if err = s.client.Create(ctx, probePod("worker2", onImage(probeOSImage))); err != nil {
		t.Fatal(err)
	}
	status, err = rec.Reconcile(ctx, s.config)
	if err != nil || status.State != lifecyclev1alpha1.UpgradeSucceeded || len(s.seen) != 0 || len(s.plans(t)) != 0 {
		t.Fatalf("a machine on the release gets no upgrade job: %+v %v, handed to SUC %d, plans %v", status, err, len(s.seen), s.plans(t))
	}
	if !strings.Contains(status.Message, "All 3 nodes run the operating system of the release") ||
		!strings.Contains(status.Message, "2 were upgraded to it by an upgrade job, 1 ran it already and were not cordoned or visited") {
		t.Errorf("two upgraded nodes and one that joined on the release: %q", status.Message)
	}

	// Another machine joins from an older image: it gets the plans, and nobody else does.
	if err = s.client.Create(ctx, probeNode("worker3", false)); err != nil {
		t.Fatal(err)
	}
	if err = s.client.Create(ctx, probePod("worker3", onImage(old))); err != nil {
		t.Fatal(err)
	}
	complete = false
	status, err = rec.Reconcile(ctx, s.config)
	if err != nil || status.State != lifecyclev1alpha1.UpgradeInProgress || len(s.seen) == 0 {
		t.Fatalf("a machine that is behind is upgraded: %+v %v", status, err)
	}
	for _, p := range s.seen {
		if got := strings.Join(excluded(p), ","); got != "cp1,worker1,worker2" {
			t.Errorf("%s must leave out every node that is on the release, got %q", p.Name, got)
		}
	}
}
