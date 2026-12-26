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
	"encoding/json"
	"strings"
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	l58Hash    = "hash-e3p14"
	l58CP1     = "cp1"
	l58CP2     = "cp2"
	l58CP3     = "cp3"
	l58W1      = "w1"
	l58W2      = "w2"
	l58CPTaint = "node-role.kubernetes.io/control-plane"
	l58SUC     = "system-upgrade-controller"
)

var (
	l58Plan = plan.OSPlanName("16.1-79.91-e3p.9", true)
	l58At   = time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)
)

func l58Node(name string, controlPlane bool, upgraded bool) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name}}}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if controlPlane {
		node.Labels[plan.ControlPlaneLabel] = labelTrue
		node.Spec.Taints = []corev1.Taint{{Key: l58CPTaint, Effect: corev1.TaintEffectNoSchedule}}
	}
	if upgraded {
		node.Labels[upgradeapi.LabelPlanName(l58Plan)] = l58Hash
	}
	return node
}

// l58Controller is a pod of the system-upgrade-controller as Rancher deploys it (labels seen in L57), tolerating the
// control plane taint; requireControlPlane adds a required node affinity to control plane nodes.
func l58Controller(name, node string, requireControlPlane bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: plan.Namespace, CreationTimestamp: metav1.NewTime(l58At.Add(-time.Hour)),
			Labels: map[string]string{upgradeapi.LabelController: l58SUC, "app.kubernetes.io/name": l58SUC},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "system-upgrade-controller-77db8d78db",
				UID: "rs", Controller: new(true)}}},
		Spec: corev1.PodSpec{NodeName: node, Tolerations: []corev1.Toleration{
			{Key: l58CPTaint, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	if requireControlPlane {
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: plan.ControlPlaneLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{labelTrue}},
			}}},
		}}}
	}
	return pod
}

// l58JobPod is a pod of an upgrade job: it carries the controller label too, and the plan label.
func l58JobPod(name, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: plan.Namespace,
			Labels:          map[string]string{upgradeapi.LabelController: l58SUC, upgradeapi.LabelPlan: l58Plan, upgradeapi.LabelNode: node},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "apply-" + node, UID: "job", Controller: new(true)}}},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func l58Desired() *upgradecattlev1.Plan {
	p := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: l58Plan, Namespace: plan.Namespace}}
	p.Spec.Concurrency = 1
	p.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: plan.ControlPlaneLabel, Operator: metav1.LabelSelectorOpExists},
	}}
	return p
}

// l58Complete is the plan as the system-upgrade-controller leaves it when it finds no node left to take.
func l58Complete() *upgradecattlev1.Plan {
	p := l58Desired()
	p.Status.LatestHash = l58Hash
	p.Status.Conditions = []genericcondition.GenericCondition{{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionTrue}}
	return p
}

func l58Reconciler(c client.Client, now time.Time) *reconcilers.SUCPlanReconciler {
	rec := reconcilers.NewSUCPlanReconciler(c)
	rec.MoveUpgradeController = true
	rec.Now = func() time.Time { return now }
	return rec
}

func l58Get(t *testing.T, c client.Client, name string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	return node
}

func l58Pods(t *testing.T, c client.Client) []string {
	t.Helper()
	pods := &corev1.PodList{}
	if err := c.List(context.Background(), pods, client.InNamespace(plan.Namespace)); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(pods.Items))
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	return names
}

func l58Record(t *testing.T, c client.Client) *reconcilers.ControllerMove {
	t.Helper()
	p := &upgradecattlev1.Plan{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: plan.Namespace, Name: l58Plan}, p); err != nil {
		t.Fatal(err)
	}
	value := p.Annotations[reconcilers.UpgradeControllerMoveAnnotation]
	if value == "" {
		return nil
	}
	// Since L59 a list with one record per node; the tests of L58 decide one node, the last record.
	var records []reconcilers.ControllerMove
	if err := json.Unmarshal([]byte(value), &records); err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 {
		return nil
	}
	return &records[len(records)-1]
}

func l58MustContain(t *testing.T, message string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(message, want) {
			t.Errorf("the status must say %q, got %q", want, message)
		}
	}
}

func l58Held(node *corev1.Node) bool {
	return node.Labels[upgradeapi.LabelPlanName(l58Plan)] == c59Disabled && node.Annotations[reconcilers.UpgradeControllerHoldAnnotation] == l58Plan
}

// L57: the controller ran on a control plane node of a 3 + 1 cluster and was stopped by that node's reboot with no
// eviction. Now its node is held before the plan exists, so the controller cannot take it first, and goes last.
func TestTheNodeOfTheUpgradeControllerIsHeldBeforeThePlanExistsAndGoesLast(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		l58Node(l58CP1, true, false), l58Node(l58CP2, true, false), l58Node(l58CP3, true, false), l58Node(l58W1, false, false),
		l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if !l58Held(l58Get(t, c, l58CP1)) {
		t.Fatalf("the node of the controller is held for the plan: %v %v", l58Get(t, c, l58CP1).Labels, l58Get(t, c, l58CP1).Annotations)
	}
	for _, name := range []string{l58CP2, l58CP3, l58W1} {
		if _, ok := l58Get(t, c, name).Labels[upgradeapi.LabelPlanName(l58Plan)]; ok {
			t.Errorf("node %s is not touched", name)
		}
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("in progress: %+v", result.Status)
	}
	l58MustContain(t, result.Status.Message, "Node cp1 is upgraded last: the system-upgrade-controller runs on it and is moved off it first")
	if l58Get(t, c, l58CP1).Spec.Unschedulable {
		t.Errorf("nothing is cordoned while other nodes are still to be upgraded")
	}
	if got := l58Pods(t, c); len(got) != 1 {
		t.Errorf("nothing is evicted yet: %v", got)
	}

	// A second pass while cp2 is being upgraded: still held, nothing evicted.
	p := &upgradecattlev1.Plan{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: plan.Namespace, Name: l58Plan}, p); err != nil {
		t.Fatal(err)
	}
	p.Status.Applying = []string{l58CP2}
	p.Status.LatestHash = l58Hash
	if err := c.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	if !l58Held(l58Get(t, c, l58CP1)) || l58Get(t, c, l58CP1).Spec.Unschedulable || len(l58Pods(t, c)) != 1 {
		t.Errorf("while another node is upgraded the node stays held and nothing is moved")
	}
}

// The whole move: once the other nodes are upgraded the node is cordoned and the controller evicted through the
// eviction API; once the new pod is ready elsewhere the node is let go, and the plan is not done before it is upgraded.
func TestTheUpgradeControllerIsEvictedAndRunsElsewhereBeforeItsNodeIsTaken(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	cp1.Annotations = map[string]string{reconcilers.UpgradeControllerHoldAnnotation: l58Plan}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Complete(),
		cp1, l58Node(l58CP2, true, true), l58Node(l58CP3, true, true), l58Node(l58W1, false, false),
		l58Controller("suc-a", l58CP1, false), l58JobPod("apply-cp2-x", l58CP2))
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("the plan is not complete while its last node is held: %+v", result.Status)
	}
	node := l58Get(t, c, l58CP1)
	if !node.Spec.Unschedulable || node.Annotations[reconcilers.UpgradeControllerCordonAnnotation] != labelTrue {
		t.Errorf("the node is cordoned for the move, so that the new pod goes elsewhere")
	}
	if !l58Held(node) {
		t.Errorf("the node stays held during the move")
	}
	if !strings.HasSuffix(node.Annotations[reconcilers.UpgradeControllerEvictedAnnotation], " suc-a") {
		t.Errorf("the eviction is noted on the node: %q", node.Annotations[reconcilers.UpgradeControllerEvictedAnnotation])
	}
	if got := l58Pods(t, c); len(got) != 1 || got[0] != "apply-cp2-x" {
		t.Errorf("the controller's pod is evicted, a job pod is not touched: %v", got)
	}
	l58MustContain(t, result.Status.Message, "pod suc-a evicted, waiting for it to run on another node")

	// The Deployment's new pod is starting on cp2: still waiting.
	starting := l58Controller("suc-b", l58CP2, false)
	starting.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := c.Create(context.Background(), starting); err != nil {
		t.Fatal(err)
	}
	rec.Now = func() time.Time { return l58At.Add(20 * time.Second) }
	result, err = rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if !l58Held(l58Get(t, c, l58CP1)) || result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("the node stays held until the new pod is ready: %+v", result.Status)
	}

	// Ready on cp2: the node is let go and made schedulable again; the plan is still in progress.
	starting.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := c.Status().Update(context.Background(), starting); err != nil {
		t.Fatal(err)
	}
	rec.Now = func() time.Time { return l58At.Add(40 * time.Second) }
	result, err = rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	node = l58Get(t, c, l58CP1)
	l58AssertLetGo(t, node)
	record := l58Record(t, c)
	if record == nil || !record.Moved || record.Node != l58CP1 || record.To != l58CP2 || record.Pod != "suc-a" {
		t.Fatalf("the move is recorded on the plan: %+v", record)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("the plan is in progress until the node is upgraded: %+v", result.Status)
	}
	l58MustContain(t, result.Status.Message, "moved off node cp1 (pod suc-a evicted) to node cp2")

	// The controller has not taken the node yet (its plan still says complete): in progress.
	result, err = rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("a plan complete only because the node was held is not done: %+v", result.Status)
	}
	l58MustContain(t, result.Status.Message, "Waiting for the system-upgrade-controller to take node cp1")

	// Upgraded: complete. Nothing is held or moved again for the plan.
	node.Labels[upgradeapi.LabelPlanName(l58Plan)] = l58Hash
	if err := c.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	result, err = rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.PlanComplete {
		t.Fatalf("complete once the node is upgraded: %+v", result.Status)
	}
	if got := l58Pods(t, c); len(got) != 2 {
		t.Errorf("the new controller pod is left alone: %v", got)
	}
}

// A single node: the controller cannot move. Nothing is held or evicted, and the status says so.
func TestOnASingleNodeTheUpgradeControllerIsNotMovedAndTheStatusSaysSo(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Node(l58CP1, true, false), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if _, ok := node.Labels[upgradeapi.LabelPlanName(l58Plan)]; ok || node.Spec.Unschedulable {
		t.Errorf("the only node is neither held nor cordoned")
	}
	if len(l58Pods(t, c)) != 1 {
		t.Errorf("nothing is evicted")
	}
	l58MustContain(t, result.Status.Message, "The system-upgrade-controller runs on node cp1 and no other node can run it: it is not moved and stops while the node reboots")
}

// A 1 + 2 cluster whose controller must run on a control plane node (required node affinity): it cannot move either.
func TestAControllerBoundToTheOnlyControlPlaneNodeIsNotMoved(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		l58Node(l58CP1, true, false), l58Node(l58W1, false, false), l58Node(l58W2, false, false), l58Controller("suc-a", l58CP1, true))
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if l58Held(l58Get(t, c, l58CP1)) {
		t.Errorf("not held: the controller has nowhere to go")
	}
	l58MustContain(t, result.Status.Message, "no other node can run it")
}

// Without the required affinity it may go to a worker of the 1 + 2: then it is moved, as the only node of the plan.
func TestOnOneControlPlaneNodeTheControllerMovesToAWorkerWhenItMay(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		l58Node(l58CP1, true, false), l58Node(l58W1, false, false), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if !l58Held(node) || !node.Spec.Unschedulable || evicted(node) == "" {
		t.Fatalf("the only node of the plan is held, cordoned and the controller evicted at once: %v %v", node.Labels, node.Annotations)
	}
}

// l58AssertLetGo: the node is let go, schedulable again, and carries nothing of the move.
func l58AssertLetGo(t *testing.T, node *corev1.Node) {
	t.Helper()
	if _, ok := node.Labels[upgradeapi.LabelPlanName(l58Plan)]; ok || node.Spec.Unschedulable {
		t.Errorf("the node is let go and schedulable again: %v unschedulable=%v", node.Labels, node.Spec.Unschedulable)
	}
	for _, key := range []string{reconcilers.UpgradeControllerHoldAnnotation, reconcilers.UpgradeControllerMovingAnnotation,
		reconcilers.UpgradeControllerCordonAnnotation, reconcilers.UpgradeControllerEvictedAnnotation} {
		if _, ok := node.Annotations[key]; ok {
			t.Errorf("annotation %s is removed", key)
		}
	}
}

func evicted(node *corev1.Node) string {
	return node.Annotations[reconcilers.UpgradeControllerEvictedAnnotation]
}

// A node whose job runs already is never given the label: the controller would remove its running job.
func TestANodeBeingUpgradedIsNotHeld(t *testing.T) {
	applying := l58Desired()
	applying.Status.Applying = []string{l58CP1}
	applying.Status.LatestHash = l58Hash
	c := testutil.NewFakeClient(testutil.NewTestScheme(), applying,
		l58Node(l58CP1, true, false), l58Node(l58CP2, true, false), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l58Get(t, c, l58CP1).Labels[upgradeapi.LabelPlanName(l58Plan)]; ok {
		t.Errorf("a node being upgraded is not held")
	}
	l58MustContain(t, result.Status.Message, "runs on node cp1, which is being upgraded already: it was not moved first")
}

// A move that does not end in time lets the node go, so that the upgrade goes on as before, and says so.
func TestAMoveThatDoesNotEndInTimeLetsTheNodeGo(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	cp1.Spec.Unschedulable = true
	cp1.Annotations = map[string]string{
		reconcilers.UpgradeControllerHoldAnnotation:    l58Plan,
		reconcilers.UpgradeControllerMovingAnnotation:  l58At.Format(time.RFC3339),
		reconcilers.UpgradeControllerCordonAnnotation:  labelTrue,
		reconcilers.UpgradeControllerEvictedAnnotation: l58At.Format(time.RFC3339) + " suc-a",
	}
	pending := l58Controller("suc-b", "", false)
	pending.Status = corev1.PodStatus{Phase: corev1.PodPending}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Complete(), cp1, l58Node(l58CP2, true, true), pending)
	rec := l58Reconciler(c, l58At.Add(4*time.Minute))

	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	if !l58Held(l58Get(t, c, l58CP1)) {
		t.Fatalf("within the wait the node stays held")
	}

	rec.Now = func() time.Time { return l58At.Add(reconcilers.DefaultControllerMoveWait + time.Second) }
	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if l58Held(node) || node.Spec.Unschedulable {
		t.Errorf("the node is let go and its cordon undone")
	}
	record := l58Record(t, c)
	if record == nil || record.Moved || !strings.Contains(record.Reason, "did not run on another node within 5m0s") {
		t.Fatalf("the plan records why: %+v", record)
	}
	l58MustContain(t, result.Status.Message, "was not moved off node cp1 before its upgrade: it did not run on another node within 5m0s")
}

// A node cordoned by somebody before the move stays cordoned after it.
func TestACordonFromBeforeTheMoveIsKept(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Spec.Unschedulable = true
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Complete(), cp1, l58Node(l58CP2, true, true), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	if _, ok := l58Get(t, c, l58CP1).Annotations[reconcilers.UpgradeControllerCordonAnnotation]; ok {
		t.Fatalf("the move did not cordon the node")
	}
	if err := c.Create(context.Background(), l58Controller("suc-b", l58CP2, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if l58Held(node) || !node.Spec.Unschedulable {
		t.Errorf("let go, and still cordoned as before the move")
	}
}

// A refused eviction (a PodDisruptionBudget answers 429) is asked again; the node stays held meanwhile.
func TestARefusedEvictionIsAskedAgain(t *testing.T) {
	refuse := true
	c := fake.NewClientBuilder().WithScheme(testutil.NewTestScheme()).
		WithObjects(l58Complete(), l58Node(l58CP1, true, false), l58Node(l58CP2, true, true), l58Controller("suc-a", l58CP1, false)).
		WithStatusSubresource(&upgradecattlev1.Plan{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, sub client.Object, opts ...client.SubResourceCreateOption) error {
				if subResource == "eviction" && refuse {
					return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 10)
				}
				return c.SubResource(subResource).Create(ctx, obj, sub, opts...)
			},
		}).Build()
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if !l58Held(node) || !node.Spec.Unschedulable || evicted(node) != "" || len(l58Pods(t, c)) != 1 {
		t.Fatalf("held and cordoned, not evicted: %v", node.Annotations)
	}
	l58MustContain(t, result.Status.Message, "its eviction was refused for now and is asked again")

	refuse = false
	rec.Now = func() time.Time { return l58At.Add(30 * time.Second) }
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	if evicted(l58Get(t, c, l58CP1)) == "" || len(l58Pods(t, c)) != 0 {
		t.Errorf("evicted on the next pass")
	}
}

// A node kept away by a fallback (C59) is not taken over, and a plan that does not reboot is not looked at.
func TestNodesHeldBySomebodyElseAndOtherPlansAreLeftAlone(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Complete(), cp1, l58Node(l58CP2, true, true), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	node := l58Get(t, c, l58CP1)
	if node.Spec.Unschedulable || len(node.Annotations) != 0 || len(l58Pods(t, c)) != 1 {
		t.Errorf("a node held by a fallback is not ours to move")
	}

	prePull := l58Desired()
	prePull.Name = plan.OSPrePullName("16.1-79.91-e3p.9")
	c2 := testutil.NewFakeClient(testutil.NewTestScheme(), l58Node(l58CP1, true, false), l58Node(l58CP2, true, false), l58Controller("suc-a", l58CP1, false))
	if _, err := l58Reconciler(c2, l58At).Reconcile(context.Background(), prePull); err != nil {
		t.Fatal(err)
	}
	if len(l58Get(t, c2, l58CP1).Labels) != 2 {
		t.Errorf("the pre-pull plan does not reboot: nothing is held for it")
	}
}

// Switched off (ELEMENTAL_MOVE_UPGRADE_CONTROLLER=false): nothing is done.
func TestMovingTheUpgradeControllerCanBeSwitchedOff(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Node(l58CP1, true, false), l58Node(l58CP2, true, false), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)
	rec.MoveUpgradeController = false
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	if l58Held(l58Get(t, c, l58CP1)) {
		t.Errorf("switched off: not held")
	}

	for value, want := range map[string]bool{"": true, labelTrue: true, "false": false, "0": false} {
		got, err := reconcilers.ParseMoveUpgradeController(func(string) string { return value })
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v", value, got, err)
		}
	}
	if got, err := reconcilers.ParseMoveUpgradeController(func(string) string { return "maybe" }); err == nil || !got {
		t.Errorf("a value that is not a boolean keeps the default and is reported")
	}
}

// The controller moved by somebody else while its old node was held: the hold is undone.
func TestAHoldIsUndoneWhenTheControllerRunsElsewhere(t *testing.T) {
	cp1 := l58Node(l58CP1, true, false)
	cp1.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	cp1.Annotations = map[string]string{reconcilers.UpgradeControllerHoldAnnotation: l58Plan}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Desired(), cp1, l58Node(l58CP2, true, true), l58Node(l58CP3, true, false),
		l58Controller("suc-b", l58CP2, false))
	rec := l58Reconciler(c, l58At)
	if _, err := rec.Reconcile(context.Background(), l58Desired()); err != nil {
		t.Fatal(err)
	}
	if l58Held(l58Get(t, c, l58CP1)) {
		t.Errorf("the hold is undone: the controller runs on an upgraded node")
	}
}
