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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const stepW3 = "w3"

// The case of lab run L62 (run 2): 3 control plane nodes and 2 workers, a worker plan that drains with a concurrency of
// 2. The two jobs cordoned their workers 2 s apart; a cluster DNS replica evicted from the first was placed on the
// second and stopped by its reboot without an eviction.
var _ = Describe("StepCordoner (L63: the nodes of one step are cordoned together before the first drain)", func() {
	var (
		ctx        context.Context
		fakeClient client.Client
		cordoner   *reconcilers.StepCordoner
		now        time.Time
	)

	workerPlan := func(concurrency int64, drain bool) *upgradecattlev1.Plan {
		p := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: stepPlanName}}
		p.Spec.Concurrency = concurrency
		p.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: plan.ControlPlaneLabel, Operator: metav1.LabelSelectorOpDoesNotExist,
		}}}
		if drain {
			p.Spec.Drain = &upgradecattlev1.DrainSpec{Force: true}
		} else {
			p.Spec.Cordon = true
		}
		return p
	}

	existingPlan := func(desired *upgradecattlev1.Plan, applying ...string) {
		p := desired.DeepCopy()
		p.Status.LatestHash = stepHash
		p.Status.Applying = applying
		Expect(fakeClient.Create(ctx, p)).To(Succeed())
	}

	setApplying := func(applying ...string) {
		p := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: plan.Namespace, Name: stepPlanName}, p)).To(Succeed())
		p.Status.Applying = applying
		Expect(fakeClient.Update(ctx, p)).To(Succeed())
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

	cordonedByStep := func(name string) bool {
		n := node(name)
		return n.Spec.Unschedulable && n.Annotations[reconcilers.StepCordonAnnotation] == stepPlanName
	}

	letGo := func(name string) bool {
		n := node(name)
		return !n.Spec.Unschedulable && n.Annotations[reconcilers.StepCordonAnnotation] == stepPlanName+"/released"
	}

	untouched := func(name string) bool {
		n := node(name)
		return !n.Spec.Unschedulable && n.Annotations[reconcilers.StepCordonAnnotation] == ""
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		now = time.Date(2026, 12, 27, 10, 15, 24, 0, time.UTC)
		cordoner = &reconcilers.StepCordoner{Client: fakeClient, Now: func() time.Time { return now }}
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true))).To(Succeed())
		}
		for _, name := range []string{stepW1, stepW2} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, false, func(n *corev1.Node) { n.Labels[workerRole] = workerValue }))).To(Succeed())
		}
	})

	It("cordons every node of the step before the plan is created, and keeps them cordoned while the plan upgrades them", func() {
		note := cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		Expect(cordonedByStep(stepW2)).To(BeTrue())
		Expect(node(stepW1).Annotations[reconcilers.StepCordonTimeAnnotation]).To(Equal("2026-12-27T10:15:24Z"))
		Expect(note).To(Equal(" Nodes w1, w2, which plan os-workers takes in one step, were cordoned together before the first of them was drained."))
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(untouched(name)).To(BeTrue(), "the control plane nodes are outside the step")
		}

		// The plan is created and takes both; then one is done (its job made it schedulable and labelled it).
		existingPlan(workerPlan(2, true), stepW1, stepW2)
		now = now.Add(time.Minute)
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		Expect(cordonedByStep(stepW2)).To(BeTrue())

		updateNode(stepW1, func(n *corev1.Node) {
			n.Spec.Unschedulable = false
			n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = stepHash
		})
		setApplying(stepW2)
		now = now.Add(20 * time.Minute)
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(untouched(stepW1)).To(BeTrue(), "the mark of an upgraded node is removed")
		Expect(cordonedByStep(stepW2)).To(BeTrue(), "a node the plan upgrades now stays cordoned, also after the wait")
	})

	It("changes nothing for a plan that takes one node at a time, or does not drain, and lets go what it cordoned before", func() {
		Expect(cordoner.CordonStep(ctx, workerPlan(1, true))).To(BeEmpty())
		Expect(cordoner.CordonStep(ctx, workerPlan(2, false))).To(BeEmpty())
		Expect(untouched(stepW1)).To(BeTrue())
		Expect(untouched(stepW2)).To(BeTrue())

		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		cordoner.CordonStep(ctx, workerPlan(1, true))
		Expect(letGo(stepW1)).To(BeTrue())
		Expect(letGo(stepW2)).To(BeTrue())
	})

	It("does not cordon a single node, and does nothing when it is nil", func() {
		updateNode(stepW2, func(n *corev1.Node) { n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = stepHash })
		Expect(cordoner.CordonStep(ctx, workerPlan(2, true))).To(BeEmpty())
		Expect(untouched(stepW1)).To(BeTrue())

		var none *reconcilers.StepCordoner
		Expect(none.CordonStep(ctx, workerPlan(2, true))).To(BeEmpty())
	})

	It("cordons the nodes the plan picked as soon as it names them, when more nodes are left than it takes at a time", func() {
		Expect(fakeClient.Create(ctx, testutil.NewTestNode(stepW3, false))).To(Succeed())
		cordoner.CordonStep(ctx, workerPlan(2, true))
		for _, name := range []string{stepW1, stepW2, stepW3} {
			Expect(untouched(name)).To(BeTrue(), "the controller picks 2 of 3 in an order not known beforehand")
		}
		existingPlan(workerPlan(2, true), stepW1, stepW3)
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		Expect(cordonedByStep(stepW3)).To(BeTrue())
		Expect(untouched(stepW2)).To(BeTrue())
	})

	It("leaves a node that was cordoned before alone, then and later", func() {
		updateNode(stepW2, func(n *corev1.Node) { n.Spec.Unschedulable = true })
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		Expect(node(stepW2).Annotations).NotTo(HaveKey(reconcilers.StepCordonAnnotation))

		cordoner.CordonStep(ctx, workerPlan(1, true))
		Expect(letGo(stepW1)).To(BeTrue())
		Expect(node(stepW2).Spec.Unschedulable).To(BeTrue(), "not ours to undo")
	})

	It("makes a node schedulable again that the step guard holds back, and the other one too when it is left alone", func() {
		cordoner.CordonStep(ctx, workerPlan(2, true))
		updateNode(stepW2, func(n *corev1.Node) {
			n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = c59Disabled
			n.Annotations[reconcilers.SpreadStepHoldAnnotation] = stepPlanName
		})
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(letGo(stepW2)).To(BeTrue())
		Expect(letGo(stepW1)).To(BeTrue(), "a step of one node is cordoned by its own job, as before")

		// Let go once: not cordoned again for the plan when the guard lets the held node go.
		updateNode(stepW2, func(n *corev1.Node) {
			delete(n.Labels, upgradeapi.LabelPlanName(stepPlanName))
			n.Annotations[reconcilers.SpreadStepHoldAnnotation] = stepPlanName + "/released"
		})
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(letGo(stepW1)).To(BeTrue())
		Expect(letGo(stepW2)).To(BeTrue())
	})

	It("keeps the node the plan upgrades already cordoned when the other one is held back", func() {
		cordoner.CordonStep(ctx, workerPlan(2, true))
		existingPlan(workerPlan(2, true), stepW1)
		updateNode(stepW2, func(n *corev1.Node) {
			n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = c59Disabled
			n.Annotations[reconcilers.UpgradeControllerHoldAnnotation] = stepPlanName
		})
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		Expect(letGo(stepW2)).To(BeTrue())
	})

	It("lets a cordoned node go when the plan does not take it in time", func() {
		cordoner.CordonStep(ctx, workerPlan(2, true))
		existingPlan(workerPlan(2, true))
		now = now.Add(reconcilers.DefaultStepCordonWait - time.Second)
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(cordonedByStep(stepW1)).To(BeTrue())

		now = now.Add(2 * time.Second)
		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(letGo(stepW1)).To(BeTrue())
		Expect(letGo(stepW2)).To(BeTrue())
	})

	It("leaves a node that fell back from its trial boot to the fallback, and makes the others schedulable again", func() {
		cordoner.CordonStep(ctx, workerPlan(2, true))
		existingPlan(workerPlan(2, true), stepW1, stepW2)
		// The fallback: w1 is recorded on the plan, both get the disabled label and drop out of status.applying.
		p := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: plan.Namespace, Name: stepPlanName}, p)).To(Succeed())
		records, err := json.Marshal([]reconcilers.FallbackRecord{{Node: stepW1}})
		Expect(err).NotTo(HaveOccurred())
		p.Annotations = map[string]string{reconcilers.TrialFallbacksAnnotation: string(records)}
		p.Status.Applying = nil
		Expect(fakeClient.Update(ctx, p)).To(Succeed())
		for _, name := range []string{stepW1, stepW2} {
			updateNode(name, func(n *corev1.Node) { n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = c59Disabled })
		}

		cordoner.CordonStep(ctx, workerPlan(2, true))
		Expect(node(stepW1).Spec.Unschedulable).To(BeTrue(), "the fallback makes it schedulable once its job is gone")
		Expect(node(stepW1).Annotations[reconcilers.StepCordonAnnotation]).To(Equal(stepPlanName + "/released"))
		Expect(letGo(stepW2)).To(BeTrue())
	})

	It("carries on after a restart of the Lifecycle Manager: what it did is on the nodes", func() {
		cordoner.CordonStep(ctx, workerPlan(2, true))
		restarted := &reconcilers.StepCordoner{Client: fakeClient, Now: func() time.Time { return now.Add(time.Minute) }}
		existingPlan(workerPlan(2, true), stepW1, stepW2)
		Expect(restarted.CordonStep(ctx, workerPlan(2, true))).To(ContainSubstring("Nodes w1, w2"))
		Expect(cordonedByStep(stepW1)).To(BeTrue())
		Expect(cordonedByStep(stepW2)).To(BeTrue())
		// The time of the first cordon is kept.
		Expect(node(stepW1).Annotations[reconcilers.StepCordonTimeAnnotation]).To(Equal("2026-12-27T10:15:24Z"))
	})

	Describe("ReleaseStaleStepCordons", func() {
		It("makes a node schedulable again whose plan is gone and did not upgrade it, after the grace time", func() {
			cordoner.CordonStep(ctx, workerPlan(2, true))
			Expect(reconcilers.ReleaseStaleStepCordons(ctx, fakeClient, now.Add(time.Minute))).To(Succeed())
			Expect(cordonedByStep(stepW1)).To(BeTrue(), "the plan is created right after its nodes are cordoned")

			Expect(reconcilers.ReleaseStaleStepCordons(ctx, fakeClient, now.Add(3*time.Minute))).To(Succeed())
			Expect(untouched(stepW1)).To(BeTrue())
			Expect(untouched(stepW2)).To(BeTrue())
		})

		It("keeps the marks of a plan that exists, and removes only the mark of an upgraded node", func() {
			cordoner.CordonStep(ctx, workerPlan(2, true))
			existingPlan(workerPlan(2, true), stepW1, stepW2)
			Expect(reconcilers.ReleaseStaleStepCordons(ctx, fakeClient, now.Add(time.Hour))).To(Succeed())
			Expect(cordonedByStep(stepW1)).To(BeTrue())

			Expect(fakeClient.Delete(ctx, &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: stepPlanName}})).To(Succeed())
			// w1 was upgraded and then cordoned again by somebody else (the drain of the next phase): left as it is.
			updateNode(stepW1, func(n *corev1.Node) { n.Labels[upgradeapi.LabelPlanName(stepPlanName)] = stepHash })
			Expect(reconcilers.ReleaseStaleStepCordons(ctx, fakeClient, now.Add(time.Hour))).To(Succeed())
			Expect(node(stepW1).Spec.Unschedulable).To(BeTrue())
			Expect(node(stepW1).Annotations).NotTo(HaveKey(reconcilers.StepCordonAnnotation))
			Expect(untouched(stepW2)).To(BeTrue())
		})

		It("does not undo the cordon of a node that another plan drains now", func() {
			cordoner.CordonStep(ctx, workerPlan(2, true))
			other := workerPlan(2, true)
			other.Name = "k8s-workers"
			other.Status.Applying = []string{stepW1}
			Expect(fakeClient.Create(ctx, other)).To(Succeed())
			Expect(reconcilers.ReleaseStaleStepCordons(ctx, fakeClient, now.Add(time.Hour))).To(Succeed())
			Expect(node(stepW1).Spec.Unschedulable).To(BeTrue())
			Expect(node(stepW1).Annotations).NotTo(HaveKey(reconcilers.StepCordonAnnotation))
			Expect(untouched(stepW2)).To(BeTrue())
		})
	})
})

var _ = Describe("OS phase with worker concurrency 2 and drain (L63)", func() {
	var (
		ctx        context.Context
		fakeClient client.Client
		reconciler *reconcilers.OSReconciler
		config     *upgrade.Config
		// atCreate records, when the worker plan is handed to the plan reconciler, which workers are cordoned.
		atCreate map[string]bool
	)

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		atCreate = nil
		recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			if desired.Spec.Concurrency == 1 {
				return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete}}, nil
			}
			atCreate = map[string]bool{}
			for _, name := range []string{stepW1, stepW2} {
				n := &corev1.Node{}
				Expect(fakeClient.Get(ctx, client.ObjectKey{Name: name}, n)).To(Succeed())
				atCreate[name] = n.Spec.Unschedulable
			}
			return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: "Plan " + desired.Name + ":"}}, nil
		}}
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true))).To(Succeed())
		}
		for _, name := range []string{stepW1, stepW2} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, false))).To(Succeed())
		}
		reconciler = reconcilers.NewOSReconciler(fakeClient, recorder)
		reconciler.CordonStep = &reconcilers.StepCordoner{Client: fakeClient}
		config = testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:16.1", "16.1"))
		config.OS.WorkerConcurrency = 2
		config.OS.DrainOpts = &upgrade.DrainOpts{ControlPlane: true, Worker: true}
	})

	It("cordons both workers before the worker plan is created", func() {
		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(atCreate).To(Equal(map[string]bool{stepW1: true, stepW2: true}))
		Expect(status.Message).To(ContainSubstring("Nodes w1, w2, which plan"))
	})

	It("cordons both workers before the step guard moves a replica out of the step, so that it cannot start on the other worker", func() {
		// Cluster DNS with both ready replicas on the two workers (the L61/L62 placement); the guard evicts one.
		Expect(fakeClient.Create(ctx, newAgentDeployment(dnsNamespace, dnsName, 2))).To(Succeed())
		at := time.Date(2026, 12, 27, 5, 37, 5, 0, time.UTC)
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-a", stepW1, at, true))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(dnsNamespace, dnsName, "coredns-b", stepW2, at.Add(time.Second), true))).To(Succeed())
		atEviction := map[string]bool{}
		watched := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj client.Object, subObj client.Object, opts ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					for _, name := range []string{stepW1, stepW2} {
						n := &corev1.Node{}
						Expect(c.Get(ctx, client.ObjectKey{Name: name}, n)).To(Succeed())
						atEviction[name] = n.Spec.Unschedulable
					}
				}
				return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
			},
		})
		now := time.Date(2026, 12, 27, 10, 15, 24, 0, time.UTC)
		reconciler.Spread = &reconcilers.Spreader{Client: watched, Deployments: []types.NamespacedName{agentKey}, Wait: 3 * time.Minute,
			Now: func() time.Time { return now }}

		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Message).To(ContainSubstring("moving pod coredns-b off node w2"))
		Expect(atEviction).To(Equal(map[string]bool{stepW1: true, stepW2: true}))
		Expect(atCreate).To(BeNil(), "the worker plan waits for the moved replica, as in L62")
	})

	It("does not cordon them without a drain", func() {
		config.OS.DrainOpts = &upgrade.DrainOpts{}
		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(atCreate).To(Equal(map[string]bool{stepW1: false, stepW2: false}))
	})
})
