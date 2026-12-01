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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// With one pass per node the Kubernetes phase normally has nothing to do. It is the second round for the nodes that
// their pass did not bring to the Kubernetes version of the release, and it must leave the other nodes alone.
var _ = Describe("KubernetesReconciler after one pass per node", func() {
	const (
		oldKubernetes = "v1.37.1+rke2r1"
		newKubernetes = "v1.37.2+rke2r1"
		cpPlanName    = "elemental-kubernetes-control-plane-v1-37-2-rke2r1"
		wkPlanName    = "elemental-kubernetes-worker-v1-37-2-rke2r1"
	)

	var (
		ctx         context.Context
		reconciler  *reconcilers.KubernetesReconciler
		fakeClient  client.Client
		mockPlanRec *testutil.MockPlanReconciler
		components  *testutil.MockPackagedComponentsHandler
		config      *upgrade.Config
		plans       map[string]*upgradecattlev1.Plan
		order       []string
	)

	withHostname := func(node *corev1.Node) {
		node.Labels[corev1.LabelHostname] = node.Name
	}

	createNode := func(name string, controlPlane bool, version string) {
		Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, controlPlane, testutil.WithVersion(version), withHostname))).To(Succeed())
	}

	// selected lists the nodes of the cluster that SUC applies the given plan to.
	selected := func(p *upgradecattlev1.Plan) []string {
		selector, err := metav1.LabelSelectorAsSelector(p.Spec.NodeSelector)
		Expect(err).NotTo(HaveOccurred())

		nodes := &corev1.NodeList{}
		Expect(fakeClient.List(ctx, nodes)).To(Succeed())

		var names []string
		for _, node := range nodes.Items {
			if selector.Matches(labels.Set(node.Labels)) {
				names = append(names, node.Name)
			}
		}
		return names
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		mockPlanRec = testutil.NewMockPlanReconciler()
		components = testutil.NewMockPackagedComponentsHandler()
		reconciler = reconcilers.NewKubernetesReconciler(fakeClient, mockPlanRec, components)

		config = testutil.NewTestConfig(testutil.WithKubernetes("registry.example.com/rke2:v1.37.2", newKubernetes))
		config.OnePass = true

		plans = map[string]*upgradecattlev1.Plan{}
		order = nil

		components.GenerateSnapshotFn = func(_ context.Context, _ *upgrade.Config) (*reconcilers.PackagedComponentsSnapshot, error) {
			return &reconcilers.PackagedComponentsSnapshot{}, nil
		}
		components.ReconcileAvailabilityFn = func(_ context.Context, _ string, _ *reconcilers.PackagedComponentsSnapshot) (*upgrade.PhaseStatus, error) {
			return &upgrade.PhaseStatus{State: lifecyclev1alpha1.K8sPackagedComponentsAvailable}, nil
		}

		// Every plan completes at once, on the nodes that it selects, as SUC reports a plan without nodes.
		mockPlanRec.ReconcileFn = func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			plans[desired.Name] = desired
			order = append(order, desired.Name)

			selector, err := metav1.LabelSelectorAsSelector(desired.Spec.NodeSelector)
			Expect(err).NotTo(HaveOccurred())
			nodes := &corev1.NodeList{}
			Expect(fakeClient.List(ctx, nodes, client.MatchingLabelsSelector{Selector: selector})).To(Succeed())

			return &reconcilers.PlanResult{
				Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete, Message: desired.Name},
				Nodes:  nodes.Items,
			}, nil
		}
	})

	Context("when one worker node was not brought to the Kubernetes version in its pass", func() {
		BeforeEach(func() {
			for _, name := range []string{nodeCP1, nodeCP2, nodeCP3} {
				createNode(name, true, newKubernetes)
			}
			createNode(nodeWorker1, false, newKubernetes)
			createNode(nodeWorker2, false, oldKubernetes)
		})

		It("creates plans that leave out the nodes that are done, so that they are not drained again", func() {
			status, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())

			// The control plane plan has no node and is complete: the worker plan follows and has work on one node.
			Expect(order).To(Equal([]string{cpPlanName, wkPlanName}))
			Expect(selected(plans[cpPlanName])).To(BeEmpty())
			Expect(selected(plans[wkPlanName])).To(ConsistOf(nodeWorker2))

			// The phase is not done while that node is not on the version.
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
			Expect(status.Message).To(ContainSubstring(wkPlanName))
		})

		It("still makes the worker plan wait for the control plane plan by its name", func() {
			_, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())
			Expect(plans[wkPlanName].Spec.Prepare.Args).To(Equal([]string{"prepare", cpPlanName}))
		})

		It("succeeds when the node is on the version, and has verified the nodes that the plans left out as well", func() {
			Expect(fakeClient.Delete(ctx, testutil.NewTestNode(nodeWorker2, false))).To(Succeed())
			createNode(nodeWorker2, false, newKubernetes)
			// The plans exist from the reconcile before, with the selectors of then.
			for _, p := range []*upgradecattlev1.Plan{
				plan.KubernetesControlPlane(config.ReleaseNamespacedName.Name, config.ReleaseVersion, newKubernetes, false),
				plan.KubernetesWorker(config.ReleaseNamespacedName.Name, config.ReleaseVersion, newKubernetes, false),
			} {
				Expect(fakeClient.Create(ctx, p)).To(Succeed())
			}

			status, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
		})

		It("does not succeed while a node that the plans left out is not ready", func() {
			Expect(fakeClient.Delete(ctx, testutil.NewTestNode(nodeCP2, true))).To(Succeed())
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(nodeCP2, true, testutil.WithVersion(newKubernetes), withHostname, func(node *corev1.Node) {
				node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
			}))).To(Succeed())

			status, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
			Expect(status.Message).To(ContainSubstring("waiting for node upgrade verification"))
			Expect(order).To(Equal([]string{cpPlanName}))
		})
	})

	Context("when a release only changes Kubernetes", func() {
		BeforeEach(func() {
			for _, name := range []string{nodeCP1, nodeCP2, nodeCP3} {
				createNode(name, true, oldKubernetes)
			}
			createNode(nodeWorker1, false, oldKubernetes)
		})

		It("creates the plans of the Kubernetes phase unchanged: every node gets its one Kubernetes pass", func() {
			_, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())

			Expect(order).To(Equal([]string{cpPlanName}))
			Expect(plans[cpPlanName]).To(Equal(plan.KubernetesControlPlane(config.ReleaseNamespacedName.Name, config.ReleaseVersion, newKubernetes, false)))
			Expect(selected(plans[cpPlanName])).To(ConsistOf(nodeCP1, nodeCP2, nodeCP3))
		})
	})

	Context("without the option", func() {
		BeforeEach(func() {
			config.OnePass = false
			for _, name := range []string{nodeCP1, nodeCP2, nodeCP3} {
				createNode(name, true, newKubernetes)
			}
			createNode(nodeWorker1, false, newKubernetes)
			createNode(nodeWorker2, false, oldKubernetes)
		})

		It("creates exactly the plans it created before, for all nodes", func() {
			_, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())

			Expect(order).To(Equal([]string{cpPlanName, wkPlanName}))
			Expect(plans[cpPlanName]).To(Equal(plan.KubernetesControlPlane(config.ReleaseNamespacedName.Name, config.ReleaseVersion, newKubernetes, false)))
			Expect(plans[wkPlanName]).To(Equal(plan.KubernetesWorker(config.ReleaseNamespacedName.Name, config.ReleaseVersion, newKubernetes, false)))
			Expect(selected(plans[cpPlanName])).To(ConsistOf(nodeCP1, nodeCP2, nodeCP3))
			Expect(selected(plans[wkPlanName])).To(ConsistOf(nodeWorker1, nodeWorker2))
		})
	})
})
