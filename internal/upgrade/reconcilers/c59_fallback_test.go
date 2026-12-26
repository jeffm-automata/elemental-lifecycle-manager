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
	"maps"
	"strings"
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	c59Plan     = "elemental-os-worker-16-1-79-91-e3p-4"
	c59Disabled = "disabled"
)

var c59At = time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)

func c59Job(name, node string) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: agentNamespace,
		Labels: map[string]string{upgradeapi.LabelPlan: c59Plan, upgradeapi.LabelNode: node}}}
}

type c59Setup struct {
	client  client.Client
	rec     *reconcilers.SUCPlanReconciler
	log     *reconcilers.AttemptLog
	desired *upgradecattlev1.Plan
}

// c59Cluster: the worker w1 fell back from its trial boot (L54 U2) and is cordoned by the drain of its job, whose
// pods keep refusing; w2 is another node of the plan with its own job.
func c59Cluster(t *testing.T, uncordon bool, extra ...client.Object) c59Setup {
	t.Helper()
	desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: c59Plan, Namespace: agentNamespace}}
	existing := desired.DeepCopy()
	existing.Status.Applying = []string{"w1"}
	objects := append([]client.Object{
		existing,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Spec: corev1.NodeSpec{Unschedulable: true}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w2"}},
		c59Job("apply-w1", "w1"), c59Job("apply-w2", "w2"),
	}, c58FallbackPods(c59Plan, c59At)...)
	objects = append(objects, extra...)
	c := testutil.NewFakeClient(testutil.NewTestScheme(), objects...)
	log := &reconcilers.AttemptLog{}
	rec := reconcilers.NewSUCPlanReconciler(c)
	rec.Attempts, rec.UncordonFallback = log, uncordon
	rec.Now = func() time.Time { return c59At.Add(18 * time.Minute) }
	return c59Setup{client: c, rec: rec, log: log, desired: desired}
}

func c59Node(t *testing.T, c client.Client, name string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	return node
}

func c59LivePlan(t *testing.T, c client.Client) *upgradecattlev1.Plan {
	t.Helper()
	p := &upgradecattlev1.Plan{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: agentNamespace, Name: c59Plan}, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func c59JobExists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Namespace: agentNamespace, Name: name}, &batchv1.Job{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// L54 finding 1: after the fallback the job (backoffLimit 99) kept starting pods that cordoned and drained the node
// again. Now the fallback stops the node's job at once and keeps the system-upgrade-controller away from the node.
func TestAFallbackStopsTheJobOfTheNodeAndKeepsTheUpgradeAwayFromIt(t *testing.T) {
	s := c59Cluster(t, false)
	result, err := s.rec.Reconcile(context.Background(), s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("the phase fails: %+v", result.Status)
	}
	for _, want := range []string{
		"node w1 fell back from the trial boot",
		"The upgrade stops here and is not retried by itself",
		"Its upgrade job is stopped: nothing cordons, drains or upgrades it again for this release unless a retry is requested",
		"Still cordoned: w1",
	} {
		if !strings.Contains(result.Status.Message, want) {
			t.Errorf("the status must say %q, got %q", want, result.Status.Message)
		}
	}

	if got := c59Node(t, s.client, "w1").Labels[upgradeapi.LabelPlanName(c59Plan)]; got != c59Disabled {
		t.Errorf("the system-upgrade-controller skips the node for the plan (label %q), got %q", upgradeapi.LabelPlanName(c59Plan), got)
	}
	if _, ok := c59Node(t, s.client, "w2").Labels[upgradeapi.LabelPlanName(c59Plan)]; ok {
		t.Errorf("another node of the plan is not touched")
	}
	if c59JobExists(t, s.client, "apply-w1") {
		t.Errorf("the job of the fallen-back node is removed, so that no further pod cordons and drains it")
	}
	if !c59JobExists(t, s.client, "apply-w2") {
		t.Errorf("the job of another node is kept")
	}
	if !c59Node(t, s.client, "w1").Spec.Unschedulable {
		t.Errorf("without UncordonFallback the node stays cordoned")
	}

	live := c59LivePlan(t, s.client)
	if !strings.Contains(live.Annotations[reconcilers.TrialFallbacksAnnotation], `"node":"w1"`) {
		t.Errorf("the fallback is recorded on the plan: %v", live.Annotations)
	}
	if live.Spec.NodeSelector != nil || live.Spec.Upgrade != nil {
		t.Errorf("the spec of the plan (and so its hash) is not changed: %+v", live.Spec)
	}
	if _, retried := live.Annotations[reconcilers.PlanRetriesAnnotation]; retried {
		t.Errorf("not retried: %v", live.Annotations)
	}
}

// The node runs the operating system it ran before, which is healthy: with UncordonFallback (the chart's default) it is
// made schedulable again once no pod of its job runs on it, and only once.
func TestAFallenBackNodeIsMadeSchedulableOnceItsJobIsGone(t *testing.T) {
	ctx := context.Background()
	// A pod of the job still runs on the node (its drain could cordon the node again): not yet.
	runningPod := withCreated(attemptPod("apply-fell3", "w1", c59Plan, corev1.PodRunning,
		[]corev1.ContainerStatus{running("drain", c59At.Add(17*time.Minute))}, nil), c59At.Add(17*time.Minute))
	s := c59Cluster(t, true, runningPod)

	result, err := s.rec.Reconcile(ctx, s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Status.Message, "Made schedulable once the pods of its stopped job are gone: w1") ||
		!c59Node(t, s.client, "w1").Spec.Unschedulable {
		t.Errorf("not while a pod of the job runs on it: %q", result.Status.Message)
	}

	// The pod is gone with the job.
	if err := s.client.Delete(ctx, runningPod); err != nil {
		t.Fatal(err)
	}
	result, err = s.rec.Reconcile(ctx, s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if c59Node(t, s.client, "w1").Spec.Unschedulable {
		t.Errorf("the node is schedulable again")
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed || !strings.Contains(result.Status.Message, "Schedulable again: w1") {
		t.Errorf("the phase stays failed and says so: %+v", result.Status)
	}

	// Somebody cordons the node afterwards: it is left so.
	node := c59Node(t, s.client, "w1")
	node.Spec.Unschedulable = true
	if err := s.client.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	result, err = s.rec.Reconcile(ctx, s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if !c59Node(t, s.client, "w1").Spec.Unschedulable || !strings.Contains(result.Status.Message, "Still cordoned: w1") {
		t.Errorf("a later cordon is not undone: %q", result.Status.Message)
	}
}

// The record outlives the pods: once the job is gone the system-upgrade-controller may call the plan complete (it no
// longer selects the node), and the phase must stay failed.
func TestTheFallbackRecordHoldsAfterThePodsAreGone(t *testing.T) {
	ctx := context.Background()
	desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: c59Plan, Namespace: agentNamespace}}
	existing := desired.DeepCopy()
	existing.Annotations = map[string]string{reconcilers.TrialFallbacksAnnotation: `[{"node":"w1","message":"` + c58FallbackMessage + `","uncordoned":true}]`}
	existing.Status.Conditions = []genericcondition.GenericCondition{{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionTrue}}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), existing,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1", Labels: map[string]string{upgradeapi.LabelPlanName(c59Plan): c59Disabled}}})
	rec := reconcilers.NewSUCPlanReconciler(c)
	rec.Attempts, rec.UncordonFallback = &reconcilers.AttemptLog{}, true

	result, err := rec.Reconcile(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed || !strings.Contains(result.Status.Message, "node w1 fell back") ||
		!strings.Contains(result.Status.Message, "Schedulable again: w1") {
		t.Errorf("failed with the recorded node: %+v", result.Status)
	}
}

// A retry on request (the Release's lifecycle.suse.com/retry-requested, C3): the fallen-back node is upgraded once
// more. The node gets the request (its upgrade step takes it once), the label that kept the system-upgrade-controller
// away is removed, the record is cleared and the Release forgets the fallback.
func TestAFallenBackNodeIsRetriedOnRequest(t *testing.T) {
	ctx := context.Background()
	s := c59Cluster(t, true)
	if _, err := s.rec.Reconcile(ctx, s.desired); err != nil {
		t.Fatal(err)
	}
	s.log.Drain()

	// The same request that the plan was created with is not a new one.
	created := c59LivePlan(t, s.client)
	created.Annotations[plan.RetryRequestAnnotation] = "2026-12-26T00:00:00Z"
	if err := s.client.Update(ctx, created); err != nil {
		t.Fatal(err)
	}
	s.desired.Annotations = map[string]string{plan.RetryRequestAnnotation: "2026-12-26T00:00:00Z"}
	if result, err := s.rec.Reconcile(ctx, s.desired); err != nil || result.Status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("an old request starts nothing: %+v %v", result, err)
	}

	const request = "2026-12-26T02:00:00Z"
	s.desired.Annotations[plan.RetryRequestAnnotation] = request
	s.rec.Now = func() time.Time { return c59At.Add(time.Hour) }
	result, err := s.rec.Reconcile(ctx, s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress ||
		!strings.Contains(result.Status.Message, "the upgrade of node w1, which fell back from its trial boot, is tried again on request ("+request+")") {
		t.Errorf("in progress again: %+v", result.Status)
	}
	node := c59Node(t, s.client, "w1")
	if node.Annotations[plan.TrialRetryAnnotation] != request {
		t.Errorf("the node gets the request: %v", node.Annotations)
	}
	if _, ok := node.Labels[upgradeapi.LabelPlanName(c59Plan)]; ok {
		t.Errorf("the system-upgrade-controller may take the node again: %v", node.Labels)
	}
	live := c59LivePlan(t, s.client)
	if _, ok := live.Annotations[reconcilers.TrialFallbacksAnnotation]; ok || live.Annotations[plan.RetryRequestAnnotation] != request {
		t.Errorf("the record is cleared and the request taken: %v", live.Annotations)
	}
	s.log.Drain() // the attempts seen in the same reconcile as the retry (the controller forgets the fallback after them)
	if got := s.log.DrainRetries(); len(got) != 1 || got[0].Node != "w1" || got[0].Plan != c59Plan {
		t.Errorf("the Release is told to forget the fallback: %+v", got)
	}

	// The pods that reported the fallback before the retry are not a new fallback.
	result, err = s.rec.Reconcile(ctx, s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State == lifecyclev1alpha1.UpgradeFailed || strings.Contains(result.Status.Message, "fell back") {
		t.Errorf("the old fallback is not counted again: %+v", result.Status)
	}
	for _, a := range s.log.Drain() {
		if plan.IsTrialFallback(a.Container, *a.ExitCode, a.Message) {
			t.Errorf("the old fallback is not reported again: %+v", a)
		}
	}

	// The node falls back again after the retry: the upgrade stops again (and the same request does not retry it).
	again := withCreated(attemptPod("apply-fell-again", "w1", c59Plan, corev1.PodFailed, nil,
		[]corev1.ContainerStatus{ended(c58Upgrade, plan.TrialFallbackExitCode, "Error", c58FallbackMessage, c59At.Add(90*time.Minute))}), c59At.Add(89*time.Minute))
	if err := s.client.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
	s.rec.Now = func() time.Time { return c59At.Add(91 * time.Minute) }
	result, err = s.rec.Reconcile(ctx, s.desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed || !strings.Contains(result.Status.Message, "node w1 fell back") {
		t.Errorf("a new fallback stops the upgrade again: %+v", result.Status)
	}
	if got := c59Node(t, s.client, "w1").Labels[upgradeapi.LabelPlanName(c59Plan)]; got != c59Disabled {
		t.Errorf("and keeps the system-upgrade-controller away again: %q", got)
	}
}

// The upgrade stops at the fallback: the plan takes no further node. Before, the refusing job held the plan's only slot;
// with the job gone the system-upgrade-controller would take the next node. A node being upgraded is left to finish, an
// upgraded node and a node that somebody else keeps away are not touched; a retry on request lets the held nodes go.
func TestAFallbackHoldsTheNodesThePlanHasNotTakenYet(t *testing.T) {
	ctx := context.Background()
	const hash = "abc123"
	const pool = "pool"
	role := map[string]string{pool: "workers"}
	node := func(name string, labels map[string]string) *corev1.Node {
		l := map[string]string{pool: "workers", corev1.LabelHostname: name}
		maps.Copy(l, labels)
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l}}
	}
	planLabel := upgradeapi.LabelPlanName(c59Plan)

	desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: c59Plan, Namespace: agentNamespace},
		Spec: upgradecattlev1.PlanSpec{NodeSelector: &metav1.LabelSelector{MatchLabels: role}}}
	existing := desired.DeepCopy()
	existing.Status.Applying = []string{"w1", "w4"}
	existing.Status.LatestHash = hash
	objects := append([]client.Object{existing,
		node("w1", nil), // fell back
		node("w2", nil), // not upgraded yet: held
		node("w3", map[string]string{planLabel: hash}), // upgraded
		node("w4", nil), // being upgraded: left to finish
		node("w5", map[string]string{planLabel: c59Disabled}), // kept away by somebody else
		node("c59-cp", map[string]string{pool: "cp"}),         // not a node of the plan
	}, c58FallbackPods(c59Plan, c59At)...)
	c := testutil.NewFakeClient(testutil.NewTestScheme(), objects...)
	rec := reconcilers.NewSUCPlanReconciler(c)
	rec.Attempts, rec.Now = &reconcilers.AttemptLog{}, func() time.Time { return c59At.Add(18 * time.Minute) }

	if _, err := rec.Reconcile(ctx, desired); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"w1": c59Disabled, "w2": c59Disabled, "w3": hash, "w4": "", "w5": c59Disabled, "c59-cp": ""}
	for name, value := range want {
		if got := c59Node(t, c, name).Labels[planLabel]; got != value {
			t.Errorf("node %s: label %q, want %q", name, got, value)
		}
	}
	if got := c59LivePlan(t, c).Annotations[reconcilers.TrialHeldNodesAnnotation]; got != "w2" {
		t.Errorf("the held nodes are named on the plan: %q", got)
	}

	desired.Annotations = map[string]string{plan.RetryRequestAnnotation: "2026-12-26T02:00:00Z"}
	rec.Now = func() time.Time { return c59At.Add(time.Hour) }
	if _, err := rec.Reconcile(ctx, desired); err != nil {
		t.Fatal(err)
	}
	want = map[string]string{"w1": "", "w2": "", "w3": hash, "w4": "", "w5": c59Disabled}
	for name, value := range want {
		if got := c59Node(t, c, name).Labels[planLabel]; got != value {
			t.Errorf("after the retry, node %s: label %q, want %q", name, got, value)
		}
	}
	if _, ok := c59LivePlan(t, c).Annotations[reconcilers.TrialHeldNodesAnnotation]; ok {
		t.Errorf("no node is held after the retry")
	}
}
