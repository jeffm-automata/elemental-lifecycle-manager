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
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("OSReconciler, pull of the OS image in advance on the control plane nodes first", func() {
	const (
		prePullName  = "elemental-os-prepull-v1-0-0"
		cpPlanName   = "elemental-os-control-plane-v1-0-0"
		wkPlanName   = "elemental-os-worker-v1-0-0"
		prePullHash  = "hash-of-the-prepull-plan"
		hostnameKey  = "kubernetes.io/hostname"
		cpLabel      = "node-role.kubernetes.io/control-plane"
		workersStart = "lifecycle.suse.com/prepull-workers-started-at"
		prePullLimit = 15 * time.Minute
		nodeC1       = "cp1"
		nodeC2       = "cp2"
		nodeC3       = "cp3"
		nodeW1       = "worker1"
		nodeW2       = "worker2"
	)

	var (
		ctx         context.Context
		reconciler  *reconcilers.OSReconciler
		fakeClient  client.Client
		mockPlanRec *testutil.MockPlanReconciler
		config      *upgrade.Config
		order       []string
		desired     map[string]*upgradecattlev1.Plan
		cpComplete  bool
		now         time.Time
	)

	withHostname := func(node *corev1.Node) {
		node.Labels[hostnameKey] = node.Name
	}

	addNodes := func(cps []string, workers []string) {
		for _, name := range cps {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true, withHostname))).To(Succeed())
		}
		for _, name := range workers {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, false, withHostname))).To(Succeed())
		}
	}

	pulled := func(names ...string) {
		for _, name := range names {
			node := &corev1.Node{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: name}, node)).To(Succeed())
			node.Labels[upgradeapi.LabelPlanName(prePullName)] = prePullHash
			Expect(fakeClient.Update(ctx, node)).To(Succeed())
		}
	}

	getPlan := func(name string) *upgradecattlev1.Plan {
		p := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: name}, p)).To(Succeed())
		return p
	}

	resolve := func(mutate func(p *upgradecattlev1.Plan)) {
		p := getPlan(prePullName)
		p.Status.LatestHash = prePullHash
		if mutate != nil {
			mutate(p)
		}
		Expect(fakeClient.Update(ctx, p)).To(Succeed())
	}

	reconcile := func() *upgrade.PhaseStatus {
		order = nil
		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		return status
	}

	// createAsSUC stores the control plane plan as the last reconcile passed it, as the real plan reconciler would have.
	createAsSUC := func() {
		Expect(desired).To(HaveKey(cpPlanName))
		Expect(fakeClient.Create(ctx, desired[cpPlanName].DeepCopy())).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		mockPlanRec = testutil.NewMockPlanReconciler()
		reconciler = reconcilers.NewOSReconciler(fakeClient, mockPlanRec)
		reconciler.PrePullWait = prePullLimit
		now = time.Date(2026, 12, 20, 5, 16, 5, 0, time.UTC)
		reconciler.Now = func() time.Time { return now }
		config = testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:v1.0.0", "v1.0.0"))
		desired = map[string]*upgradecattlev1.Plan{}
		cpComplete = false

		mockPlanRec.ReconcileFn = func(_ context.Context, p *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			order = append(order, p.Name)
			desired[p.Name] = p.DeepCopy()
			if p.Name == cpPlanName && cpComplete {
				return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete}}, nil
			}
			return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: p.Name}}, nil
		}
	})

	Context("3 control plane nodes and 1 worker (lab run L26)", func() {
		BeforeEach(func() {
			addNodes([]string{nodeC1, nodeC2, nodeC3}, []string{nodeW1})
		})

		It("creates the pre-pull plan for the control plane nodes only", func() {
			reconcile()
			prePull := getPlan(prePullName)
			Expect(plan.IsControlPlaneFirst(prePull)).To(BeTrue())
			Expect(prePull.Spec.NodeSelector.MatchExpressions).To(ContainElement(metav1.LabelSelectorRequirement{
				Key: cpLabel, Operator: metav1.LabelSelectorOpExists,
			}))
			Expect(prePull.Annotations).NotTo(HaveKey(workersStart))
		})

		It("creates the control plane plan as soon as one control plane node has the image, kept to that node", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)

			status := reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			hostnames, limited := plan.OnlyNodesOf(desired[cpPlanName])
			Expect(limited).To(BeTrue())
			Expect(hostnames).To(Equal([]string{nodeC2}))
			Expect(status.Message).To(Equal(cpPlanName))

			// The worker nodes do not pull yet: two control plane nodes still have to.
			Expect(plan.IsControlPlaneFirst(getPlan(prePullName))).To(BeTrue())
		})

		It("adds the control plane nodes to the plan as they get the image, and never takes one out", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)
			reconcile()
			createAsSUC()

			pulled(nodeC1)
			reconcile()
			hostnames, limited := plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(limited).To(BeTrue())
			Expect(hostnames).To(Equal([]string{nodeC1, nodeC2}))

			// A label that goes away (it should not) does not take a node out of the plan.
			node := &corev1.Node{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: nodeC1}, node)).To(Succeed())
			delete(node.Labels, upgradeapi.LabelPlanName(prePullName))
			Expect(fakeClient.Update(ctx, node)).To(Succeed())
			reconcile()
			hostnames, _ = plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(hostnames).To(Equal([]string{nodeC1, nodeC2}))
		})

		It("lets the plan take all of its nodes, and the worker nodes pull, once every control plane node has the image", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)
			reconcile()
			createAsSUC()

			now = now.Add(6 * time.Minute)
			pulled(nodeC1, nodeC3)
			reconcile()

			_, limited := plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(limited).To(BeFalse())
			prePull := getPlan(prePullName)
			Expect(plan.IsControlPlaneFirst(prePull)).To(BeFalse())
			Expect(prePull.Annotations).To(HaveKeyWithValue(workersStart, "2026-12-20T05:22:05Z"))
			// The hash the nodes carry is unchanged: the node selector is not part of it.
			Expect(prePull.Status.LatestHash).To(Equal(prePullHash))
		})

		It("does not report a limited control plane plan as complete while nodes are left out", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)
			reconcile()
			createAsSUC()

			cpComplete = true
			status := reconcile()
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
			Expect(status.Message).To(ContainSubstring("waiting for it to be pulled in advance on the others before they are upgraded"))
			Expect(status.Message).To(HaveSuffix("cp1, cp3"))
			// One worker, so the worker plan runs after the control plane plan; it must not start now.
			Expect(order).To(Equal([]string{cpPlanName}))
		})

		It("lets the plan take all of its nodes, and the worker nodes pull, when the wait is over", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)
			reconcile()
			createAsSUC()

			now = now.Add(prePullLimit)
			reconcile()
			_, limited := plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(limited).To(BeFalse())
			Expect(plan.IsControlPlaneFirst(getPlan(prePullName))).To(BeFalse())
		})

		It("lets the plan take all of its nodes, and the worker nodes pull, when a pre-pull job failed", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)
			reconcile()
			createAsSUC()

			resolve(func(p *upgradecattlev1.Plan) {
				p.Status.Conditions = append(p.Status.Conditions, genericcondition.GenericCondition{
					Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: reconcilers.PlanReasonJobFailed,
				})
			})
			reconcile()
			_, limited := plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(limited).To(BeFalse())
			Expect(plan.IsControlPlaneFirst(getPlan(prePullName))).To(BeFalse())
		})

		It("lets the plan take all of its nodes when the pre-pull plan was removed", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC2)
			reconcile()
			createAsSUC()

			Expect(fakeClient.Delete(ctx, getPlan(prePullName))).To(Succeed())
			reconcile()
			_, limited := plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(limited).To(BeFalse())
		})

		It("never limits a control plane plan that exists without a limit", func() {
			reconcile()
			resolve(nil)
			cpPlan, err := plan.OSControlPlane(config.ReleaseNamespacedName.Name, config.OS.Image, config.OS.Version, config.ReleaseVersion, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeClient.Create(ctx, cpPlan)).To(Succeed())
			pulled(nodeC2)

			reconcile()
			_, limited := plan.OnlyNodesOf(getPlan(cpPlanName))
			Expect(limited).To(BeFalse())
			_, limited = plan.OnlyNodesOf(desired[cpPlanName])
			Expect(limited).To(BeFalse())
			// Nothing waits for the control plane nodes any more, so the worker nodes pull.
			Expect(plan.IsControlPlaneFirst(getPlan(prePullName))).To(BeFalse())
		})

		It("pulls on every node in the order of the pre-pull plan and does not limit the plan when the wait is switched off", func() {
			reconciler.PrePullWait = 0
			reconcile()
			Expect(plan.IsControlPlaneFirst(getPlan(prePullName))).To(BeFalse())
			Expect(order).To(Equal([]string{cpPlanName}))
			_, limited := plan.OnlyNodesOf(desired[cpPlanName])
			Expect(limited).To(BeFalse())
		})

		It("waits for the worker to pull before the worker plan is created, after the control plane plan", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC1, nodeC2, nodeC3)
			reconcile()
			createAsSUC()

			cpComplete = true
			status := reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			Expect(status.Message).To(ContainSubstring("pulled in advance on the worker nodes before they are upgraded"))
			Expect(status.Message).To(HaveSuffix(nodeW1))

			pulled(nodeW1)
			reconcile()
			Expect(order).To(Equal([]string{cpPlanName, wkPlanName}))
		})
	})

	Context("3 control plane nodes and 2 worker nodes, worker plan beside the control plane plan", func() {
		BeforeEach(func() {
			addNodes([]string{nodeC1, nodeC2, nodeC3}, []string{nodeW1, nodeW2})
		})

		It("holds the worker plan, not the control plane plan, until the worker nodes have pulled", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC1)

			// The worker nodes have not had their turn: the worker plan waits, the control plane plan runs.
			status := reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			Expect(status.Message).To(ContainSubstring("pulled in advance on the worker nodes, after the control plane nodes: worker1, worker2"))
			createAsSUC()

			now = now.Add(7 * time.Minute)
			pulled(nodeC2, nodeC3)
			status = reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			Expect(status.Message).To(ContainSubstring("(at most 15m0s more): worker1, worker2"))

			pulled(nodeW1)
			now = now.Add(5 * time.Minute)
			status = reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			Expect(status.Message).To(ContainSubstring("(at most 10m0s more): worker2"))

			pulled(nodeW2)
			reconcile()
			Expect(order).To(Equal([]string{cpPlanName, wkPlanName}))
		})

		It("creates the worker plan when its wait, counted from the widening of the pre-pull, is over", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC1, nodeC2, nodeC3)
			now = now.Add(10 * time.Minute)
			reconcile()
			createAsSUC()
			Expect(getPlan(prePullName).Annotations).To(HaveKeyWithValue(workersStart, "2026-12-20T05:26:05Z"))

			// 15 min after the pre-pull plan was created, but only 5 min after the worker nodes could pull.
			now = now.Add(5 * time.Minute)
			reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))

			now = now.Add(10 * time.Minute)
			reconcile()
			Expect(order).To(Equal([]string{cpPlanName, wkPlanName}))
		})
	})

	Context("1 control plane node and no worker", func() {
		BeforeEach(func() {
			addNodes([]string{nodeC1}, nil)
		})

		It("holds the plan until the node has the image, then creates it without a limit", func() {
			status := reconcile()
			Expect(order).To(BeEmpty())
			Expect(status.Message).To(HaveSuffix(nodeC1))

			resolve(nil)
			pulled(nodeC1)
			reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			_, limited := plan.OnlyNodesOf(desired[cpPlanName])
			Expect(limited).To(BeFalse())
		})
	})

	Context("control plane nodes that carry the worker role too", func() {
		BeforeEach(func() {
			for _, name := range []string{nodeC1, nodeC2} {
				node := testutil.NewTestNode(name, true, withHostname)
				node.Labels["node-role.kubernetes.io/worker"] = labelTrue
				Expect(fakeClient.Create(ctx, node)).To(Succeed())
			}
		})

		It("pulls on them first and creates no worker plan", func() {
			reconcile()
			resolve(nil)
			pulled(nodeC1)
			reconcile()
			Expect(order).To(Equal([]string{cpPlanName}))
			hostnames, _ := plan.OnlyNodesOf(desired[cpPlanName])
			Expect(hostnames).To(Equal([]string{nodeC1}))
		})
	})
})
