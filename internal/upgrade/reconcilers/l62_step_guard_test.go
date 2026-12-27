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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	dnsNamespace = "kube-system"
	dnsName      = "rke2-coredns-rke2-coredns"
	stepW1       = "w1"
	stepW2       = "w2"
	stepPlanName = "os-workers"
	stepHash     = "hash-1"
	workerRole   = "role"
	workerValue  = "worker"
)

// The case of lab run L61: 3 control plane nodes and 2 workers, a worker plan with a concurrency of 2, and cluster DNS
// with both of its ready replicas on the two workers.
var _ = Describe("Spreader.GuardStep (L62: the nodes one step of a plan takes together)", func() {
	var (
		ctx        context.Context
		fakeClient client.Client
		spreader   *reconcilers.Spreader
		now        time.Time
		created    time.Time
	)

	workerPlan := func(concurrency int64) *upgradecattlev1.Plan {
		p := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: stepPlanName}}
		p.Spec.Concurrency = concurrency
		p.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: plan.ControlPlaneLabel, Operator: metav1.LabelSelectorOpDoesNotExist,
		}}}
		return p
	}

	// existingPlan stores the plan as the system-upgrade-controller would see it, with its hash and the nodes it upgrades now.
	existingPlan := func(concurrency int64, applying ...string) {
		p := workerPlan(concurrency)
		p.Status.LatestHash = stepHash
		p.Status.Applying = applying
		Expect(fakeClient.Create(ctx, p)).To(Succeed())
	}

	dnsPods := func() []string {
		pods := &corev1.PodList{}
		Expect(fakeClient.List(ctx, pods, client.InNamespace(dnsNamespace))).To(Succeed())
		names := make([]string, 0, len(pods.Items))
		for _, pod := range pods.Items {
			names = append(names, pod.Name+"@"+pod.Spec.NodeName)
		}
		return names
	}

	node := func(name string) *corev1.Node {
		n := &corev1.Node{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Name: name}, n)).To(Succeed())
		return n
	}

	updateNode := func(name string, mutate func(node *corev1.Node)) {
		n := node(name)
		mutate(n)
		Expect(fakeClient.Update(ctx, n)).To(Succeed())
	}

	held := func(name string) bool {
		n := node(name)
		return n.Labels[upgradeapi.LabelPlanName(stepPlanName)] == "disabled" && n.Annotations[reconcilers.SpreadStepHoldAnnotation] == stepPlanName
	}

	upgradedByPlan := func(name string) {
		updateNode(name, func(n *corev1.Node) { n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = stepHash })
	}

	// pinToWorkers keeps the pods of the Deployment off the control plane nodes: they cannot be moved out of the step.
	pinToWorkers := func() {
		deployment := &appsv1.Deployment{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: dnsNamespace, Name: dnsName}, deployment)).To(Succeed())
		deployment.Spec.Template.Spec.NodeSelector = map[string]string{workerRole: workerValue}
		Expect(fakeClient.Update(ctx, deployment)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		now = time.Date(2026, 12, 27, 6, 2, 0, 0, time.UTC)
		created = time.Date(2026, 12, 27, 5, 37, 5, 0, time.UTC)
		spreader = &reconcilers.Spreader{
			Client: fakeClient, Deployments: []types.NamespacedName{agentKey}, Wait: 3 * time.Minute,
			Now: func() time.Time { return now },
		}
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true))).To(Succeed())
		}
		for _, name := range []string{stepW1, stepW2} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, false, func(n *corev1.Node) { n.Labels[workerRole] = workerValue }))).To(Succeed())
		}
		Expect(fakeClient.Create(ctx, newAgentDeployment(dnsNamespace, dnsName, 2))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-a", stepW1, created, true))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-b", stepW2, created.Add(time.Second), true))).To(Succeed())
	})

	It("is not caught by the one-node check of Spread", func() {
		spreader.Deployments = []types.NamespacedName{{Namespace: dnsNamespace, Name: dnsName}}
		Expect(spreader.Spread(ctx)).To(BeEmpty())
		Expect(dnsPods()).To(HaveLen(2))
	})

	It("moves a replica out of the step before the plan is created, then lets the plan be created at its concurrency", func() {
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).NotTo(BeNil())
		Expect(guard.Hold.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		Expect(guard.Hold.Message).To(Equal("Waiting for replicas to run outside the 2 nodes that plan os-workers may take together " +
			"(at most 3m0s more): kube-system/rke2-coredns-rke2-coredns: moving pod coredns-b off node w2"))
		Expect(dnsPods()).To(ConsistOf("coredns-a@w1"))

		// The replacement is starting: still held.
		replacement := newAgentPod(dnsNamespace, dnsName, "coredns-c", "", now, false)
		Expect(fakeClient.Create(ctx, replacement)).To(Succeed())
		now = now.Add(10 * time.Second)
		guard = spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).NotTo(BeNil())
		Expect(guard.Hold.Message).To(ContainSubstring("1 pod(s) starting or stopping"))

		// It runs on a control plane node: nothing is held, no node is held back, the plan keeps its concurrency.
		Expect(fakeClient.Delete(ctx, replacement)).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-c", spreadCP2, now, true))).To(Succeed())
		now = now.Add(10 * time.Second)
		guard = spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard).To(Equal(reconcilers.StepGuard{}))
		Expect(held(stepW1) || held(stepW2)).To(BeFalse())
	})

	It("keeps holding the creation while the moved replica starts, also when the control plane plan is guarded in the same pass", func() {
		// The OS phase calls GuardStep for every plan of a pass, the control plane plan (concurrency 1) first. In lab run
		// L62 that call forgot the move made for the worker plan, which was then created 2 s after the eviction, while
		// the moved replica was still starting: cluster DNS failed for up to 5 s in a row when the drain evicted the other.
		controlPlane := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: "os-control-plane"}}
		controlPlane.Spec.Concurrency = 1
		controlPlane.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: plan.ControlPlaneLabel, Operator: metav1.LabelSelectorOpExists,
		}}}

		Expect(spreader.GuardStep(ctx, controlPlane)).To(Equal(reconcilers.StepGuard{}))
		Expect(spreader.GuardStep(ctx, workerPlan(2)).Hold).NotTo(BeNil())
		Expect(dnsPods()).To(ConsistOf("coredns-a@w1"))

		// The replacement is scheduled on a control plane node and not ready yet.
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-c", spreadCP2, now, false))).To(Succeed())
		now = now.Add(3 * time.Second)
		Expect(spreader.GuardStep(ctx, controlPlane)).To(Equal(reconcilers.StepGuard{}))
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).NotTo(BeNil(), "the worker plan is not created while the moved replica starts")
		Expect(guard.Hold.Message).To(ContainSubstring("1 pod(s) starting or stopping"))
	})

	It("holds one node back when no node outside the step can run a replica, and never holds the plan's creation for it", func() {
		pinToWorkers()
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).To(BeNil())
		Expect(guard.InProgress).To(BeTrue())
		Expect(guard.Note).To(Equal(" Node w2 is held back from this step of plan os-workers: all 2 ready replicas of " +
			"kube-system/rke2-coredns-rke2-coredns run on nodes w1, w2, which the plan would take together."))
		Expect(held(stepW2)).To(BeTrue())
		Expect(held(stepW1)).To(BeFalse())
		Expect(dnsPods()).To(HaveLen(2), "nothing is evicted when no node outside the step can run it")
	})

	It("lets the held node go once its replicas no longer depend on it, and keeps the plan in progress until it is upgraded", func() {
		pinToWorkers()
		spreader.GuardStep(ctx, workerPlan(2))
		existingPlan(2, stepW1)

		// While w1 is upgraded its replica moved to w2 (drained by the plan) and the plan upgraded w1.
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(held(stepW2)).To(BeTrue(), "still needed while w1 is upgraded")
		Expect(guard.InProgress).To(BeTrue())

		Expect(fakeClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: dnsNamespace, Name: "coredns-a"}})).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-d", stepW1, now, true))).To(Succeed())
		upgradedByPlan(stepW1)
		p := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: stepPlanName}, p)).To(Succeed())
		p.Status.Applying = nil
		Expect(fakeClient.Update(ctx, p)).To(Succeed())

		// coredns runs on w1 (upgraded) and w2: w2 may go now.
		guard = spreader.GuardStep(ctx, workerPlan(2))
		Expect(held(stepW2)).To(BeFalse())
		Expect(node(stepW2).Labels).NotTo(HaveKey(upgradeapi.LabelPlanName(stepPlanName)))
		Expect(node(stepW2).Annotations[reconcilers.SpreadStepHoldAnnotation]).To(Equal(stepPlanName + "/released"))
		Expect(guard.InProgress).To(BeTrue())

		// Complete as the system-upgrade-controller may say before it sees w2 again: not complete.
		status := guard.Note
		Expect(status).To(BeEmpty())

		upgradedByPlan(stepW2)
		guard = spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard).To(Equal(reconcilers.StepGuard{}))
		Expect(node(stepW2).Annotations).NotTo(HaveKey(reconcilers.SpreadStepHoldAnnotation))
	})

	It("never blocks: when only held nodes are left and none is upgraded, one is let go and the status says so", func() {
		pinToWorkers()
		spreader.GuardStep(ctx, workerPlan(2))
		Expect(held(stepW2)).To(BeTrue())
		existingPlan(2)
		upgradedByPlan(stepW1)
		// The replica of w1 came back to w2: both run on the only node left.
		Expect(fakeClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: dnsNamespace, Name: "coredns-a"}})).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-e", stepW2, now, true))).To(Succeed())

		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(held(stepW2)).To(BeFalse())
		Expect(guard.InProgress).To(BeTrue())
		Expect(guard.Note).To(ContainSubstring("Node w2 is taken although replicas of a Deployment run only on it and on nodes held back: no other node is left for plan os-workers."))
	})

	It("groups after the wait when the moved replica does not get ready", func() {
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).NotTo(BeNil())
		// The replacement is placed on w2 again and does not get ready. (One that is ready on a node of the step again is
		// grouped at once, without a second move: l66_step_moves_test.go.)
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-f", stepW2, now, false))).To(Succeed())
		now = now.Add(30 * time.Second)
		guard = spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).NotTo(BeNil())
		Expect(guard.Hold.Message).To(ContainSubstring("1 pod(s) starting or stopping"))

		now = now.Add(3 * time.Minute)
		guard = spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).To(BeNil())
		Expect(held(stepW1)).NotTo(Equal(held(stepW2)), "exactly one worker is held back")
		Expect(guard.Note).To(ContainSubstring("is held back from this step of plan os-workers"))
	})

	It("does not hold the creation at all with a wait of zero", func() {
		spreader.Wait = 0
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Hold).To(BeNil())
		Expect(dnsPods()).To(HaveLen(1), "the move is still made")
		// The plan may take the step before the replacement is ready: the node of the replica that stays is held back.
		Expect(held(stepW1)).To(BeTrue())
		Expect(held(stepW2)).To(BeFalse())
		Expect(guard.Note).To(Equal(" Node w1 is held back from this step of plan os-workers: all 1 ready replicas of " +
			"kube-system/rke2-coredns-rke2-coredns run on nodes w1, which the plan would take together."))
	})

	It("does nothing for a plan that takes one node at a time, and lets a node held before go", func() {
		pinToWorkers()
		spreader.GuardStep(ctx, workerPlan(2))
		Expect(held(stepW2)).To(BeTrue())

		guard := spreader.GuardStep(ctx, workerPlan(1))
		Expect(guard.Hold).To(BeNil())
		Expect(guard.Note).To(BeEmpty())
		Expect(held(stepW2)).To(BeFalse())
		Expect(dnsPods()).To(HaveLen(2))
	})

	It("leaves a Deployment with one replica alone, and one with a replica outside the step", func() {
		Expect(fakeClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: dnsNamespace, Name: "coredns-b"}})).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-b", spreadCP1, created, true))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentDeployment("cattle-system", "rancher-webhook", 1))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod("cattle-system", "rancher-webhook", "webhook-a", stepW1, created, true))).To(Succeed())

		Expect(spreader.GuardStep(ctx, workerPlan(2))).To(Equal(reconcilers.StepGuard{}))
		Expect(dnsPods()).To(HaveLen(2))
	})

	It("names a Deployment whose replicas all run on nodes being upgraded already", func() {
		pinToWorkers()
		existingPlan(2, stepW1, stepW2)
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard.Note).To(Equal(" All 2 ready replicas of kube-system/rke2-coredns-rke2-coredns run on nodes being upgraded together (w1, w2): none is kept ready."))
		Expect(held(stepW1) || held(stepW2)).To(BeFalse())
	})

	It("does not count or touch a node held back by somebody else", func() {
		pinToWorkers()
		updateNode(stepW2, func(n *corev1.Node) {
			n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = "disabled"
			n.Annotations = map[string]string{reconcilers.UpgradeControllerHoldAnnotation: stepPlanName}
		})
		guard := spreader.GuardStep(ctx, workerPlan(2))
		Expect(guard).To(Equal(reconcilers.StepGuard{}))
		Expect(node(stepW2).Annotations).To(Equal(map[string]string{reconcilers.UpgradeControllerHoldAnnotation: stepPlanName}))
	})

	It("does nothing when it is nil", func() {
		var none *reconcilers.Spreader
		Expect(none.GuardStep(ctx, workerPlan(2))).To(Equal(reconcilers.StepGuard{}))
	})
})

var _ = Describe("OS phase with worker concurrency 2 (L62)", func() {
	var (
		ctx        context.Context
		fakeClient client.Client
		seen       []*upgradecattlev1.Plan
		reconciler *reconcilers.OSReconciler
		config     *upgrade.Config
	)

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		seen = nil
		recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			seen = append(seen, desired)
			if _, isControlPlane := desired.Spec.NodeSelector.MatchLabels[plan.ControlPlaneLabel]; isControlPlane || desired.Spec.Concurrency == 1 {
				return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete}}, nil
			}
			return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: "Plan " + desired.Name + ":"}}, nil
		}}
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true))).To(Succeed())
		}
		for _, name := range []string{stepW1, stepW2} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, false, func(n *corev1.Node) { n.Labels[workerRole] = workerValue }))).To(Succeed())
		}
		deployment := newAgentDeployment(dnsNamespace, dnsName, 2)
		deployment.Spec.Template.Spec.NodeSelector = map[string]string{workerRole: workerValue}
		Expect(fakeClient.Create(ctx, deployment)).To(Succeed())
		at := time.Date(2026, 12, 27, 5, 37, 5, 0, time.UTC)
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-a", stepW1, at, true))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-b", stepW2, at, true))).To(Succeed())

		now := time.Date(2026, 12, 27, 6, 2, 0, 0, time.UTC)
		reconciler = reconcilers.NewOSReconciler(fakeClient, recorder)
		reconciler.Spread = &reconcilers.Spreader{Client: fakeClient, Deployments: []types.NamespacedName{agentKey}, Wait: 3 * time.Minute,
			Now: func() time.Time { return now }}
		config = testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:16.1", "16.1"))
		config.OS.WorkerConcurrency = 2
	})

	It("does not let the worker plan take both workers while they run every ready replica of a Deployment", func() {
		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())

		var worker *upgradecattlev1.Plan
		for _, p := range seen {
			if p.Spec.Concurrency == 2 {
				worker = p
			}
		}
		Expect(worker).NotTo(BeNil(), "the worker plan keeps its concurrency of 2")
		Expect(status.Message).To(ContainSubstring("Node w2 is held back from this step of plan " + worker.Name))

		w2 := &corev1.Node{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Name: stepW2}, w2)).To(Succeed())
		Expect(w2.Labels[upgradeapi.LabelPlanName(worker.Name)]).To(Equal("disabled"))
	})
})
