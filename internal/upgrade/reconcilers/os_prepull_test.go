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

var _ = Describe("OSReconciler, control plane plan and the pull of the OS image in advance", func() {
	const (
		prePullName  = "elemental-os-prepull-v1-0-0"
		cpPlanName   = "elemental-os-control-plane-v1-0-0"
		prePullHash  = "hash-of-the-prepull-plan"
		hostnameKey  = "kubernetes.io/hostname"
		prePullLimit = 20 * time.Minute
		jobFailed    = "JobFailed"
		firstCP      = "cp1"
		secondCP     = "cp2"
		thirdCP      = "cp3"
	)

	var (
		ctx         context.Context
		reconciler  *reconcilers.OSReconciler
		fakeClient  client.Client
		mockPlanRec *testutil.MockPlanReconciler
		config      *upgrade.Config
		order       []string
		now         time.Time
		desiredCP   *upgradecattlev1.Plan
	)

	limitOf := func(p *upgradecattlev1.Plan) []string {
		Expect(p).NotTo(BeNil())
		hostnames, limited := plan.OnlyNodesOf(p)
		Expect(limited).To(BeTrue())
		return hostnames
	}

	withHostname := func(node *corev1.Node) {
		node.Labels[hostnameKey] = node.Name
	}

	// pulled marks the node as one on which the pre-pull job succeeded, as the system-upgrade-controller does.
	pulled := func(name, hash string) {
		node := &corev1.Node{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Name: name}, node)).To(Succeed())
		node.Labels[upgradeapi.LabelPlanName(prePullName)] = hash
		Expect(fakeClient.Update(ctx, node)).To(Succeed())
	}

	// resolve gives the pre-pull plan the hash that the system-upgrade-controller computes for it.
	resolve := func(mutate func(p *upgradecattlev1.Plan)) {
		p := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: prePullName}, p)).To(Succeed())
		p.Status.LatestHash = prePullHash
		if mutate != nil {
			mutate(p)
		}
		Expect(fakeClient.Update(ctx, p)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		mockPlanRec = testutil.NewMockPlanReconciler()
		reconciler = reconcilers.NewOSReconciler(fakeClient, mockPlanRec)
		reconciler.PrePullWait = prePullLimit
		now = time.Date(2026, 12, 19, 10, 47, 24, 0, time.UTC)
		reconciler.Now = func() time.Time { return now }

		config = testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:v1.0.0", "v1.0.0"))
		order = nil

		for _, name := range []string{firstCP, secondCP, thirdCP} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true, withHostname))).To(Succeed())
		}
		Expect(fakeClient.Create(ctx, testutil.NewTestNode("worker1", false, withHostname))).To(Succeed())

		desiredCP = nil
		mockPlanRec.ReconcileFn = func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			order = append(order, desired.Name)
			if desired.Name == cpPlanName {
				desiredCP = desired.DeepCopy()
			}
			return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: desired.Name}}, nil
		}
	})

	It("creates the pre-pull plan, with the time it started, and holds every upgrade plan back while the control plane nodes pull", func() {
		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())

		prePull := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: prePullName}, prePull)).To(Succeed())
		Expect(prePull.Annotations).To(HaveKeyWithValue("lifecycle.suse.com/prepull-started-at", "2026-12-19T10:47:24Z"))

		// Neither the control plane plan nor the worker plan (which an OS only upgrade starts at the same time) exists.
		Expect(order).To(BeEmpty())
		Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		Expect(status.Message).To(ContainSubstring("pulled in advance on the control plane nodes"))
		Expect(status.Message).To(ContainSubstring("(at most 20m0s more): cp1, cp2, cp3"))
		Expect(status.Message).NotTo(ContainSubstring("worker1"))
	})

	// Since 0.3.1-e3p.20 the plan is no longer held until every control plane node has the image: it is created, kept
	// to the nodes that have it. A node with the hash of another version of the pre-pull plan still does not count.
	It("keeps a control plane node that has not pulled, or carries the hash of another version of the plan, out of the plan", func() {
		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		resolve(nil)
		pulled(firstCP, prePullHash)
		pulled(secondCP, prePullHash)
		pulled(thirdCP, "hash-of-an-older-plan")

		now = now.Add(5 * time.Minute)
		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(Equal([]string{cpPlanName}))
		Expect(limitOf(desiredCP)).To(Equal([]string{firstCP, secondCP}))
	})

	It("holds while the system-upgrade-controller has not resolved the pre-pull plan yet", func() {
		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		pulled(firstCP, prePullHash)
		pulled(secondCP, prePullHash)
		pulled(thirdCP, prePullHash)

		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(BeEmpty())
	})

	It("creates the plans once every control plane node has the image, whatever the worker nodes have", func() {
		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		resolve(nil)
		for _, name := range []string{firstCP, secondCP, thirdCP} {
			pulled(name, prePullHash)
		}

		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
		Expect(order[0]).To(Equal(cpPlanName))
		Expect(status.Message).NotTo(ContainSubstring("pulled in advance"))
	})

	It("does not wait for a control plane node that is not ready", func() {
		node := &corev1.Node{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Name: thirdCP}, node)).To(Succeed())
		node.Status.Conditions[0].Status = corev1.ConditionFalse
		Expect(fakeClient.Status().Update(ctx, node)).To(Succeed())
		Expect(fakeClient.Get(ctx, client.ObjectKey{Name: thirdCP}, node)).To(Succeed())
		Expect(node.Status.Conditions[0].Status).To(Equal(corev1.ConditionFalse))

		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		resolve(nil)
		pulled(firstCP, prePullHash)
		pulled(secondCP, prePullHash)

		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
	})

	It("creates the plans when the wait is over, although the image is not everywhere", func() {
		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		resolve(nil)
		pulled(firstCP, prePullHash)

		// Since 0.3.1-e3p.20 the plan is created before the wait is over, kept to the node that has the image.
		now = now.Add(prePullLimit - time.Second)
		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
		Expect(limitOf(desiredCP)).To(Equal([]string{firstCP}))

		now = now.Add(time.Second)
		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
		_, limited := plan.OnlyNodesOf(desiredCP)
		Expect(limited).To(BeFalse())
	})

	It("creates the plans when a job of the pre-pull plan has failed", func() {
		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		resolve(func(p *upgradecattlev1.Plan) {
			p.Status.Conditions = append(p.Status.Conditions, genericcondition.GenericCondition{
				Type:   string(upgradecattlev1.PlanComplete),
				Status: corev1.ConditionFalse,
				Reason: jobFailed,
			})
		})

		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
	})

	It("does not wait for a pre-pull plan that does not say when it started (created by an older Lifecycle Manager)", func() {
		older := plan.OSPrePull(config.ReleaseNamespacedName.Name, config.OS.Image, config.OS.Version, config.ReleaseVersion, "")
		Expect(fakeClient.Create(ctx, older)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
	})

	It("counts the wait from the creation time when the annotation is missing", func() {
		older := plan.OSPrePull(config.ReleaseNamespacedName.Name, config.OS.Image, config.OS.Version, config.ReleaseVersion, "")
		older.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
		Expect(fakeClient.Create(ctx, older)).To(Succeed())
		stored := &upgradecattlev1.Plan{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(older), stored)).To(Succeed())
		if stored.CreationTimestamp.IsZero() {
			Skip("the fake client does not keep a creation time")
		}

		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(BeEmpty())
		Expect(status.Message).To(ContainSubstring("(at most 19m0s more)"))
	})

	It("does not hold back a control plane plan that exists already", func() {
		cpPlan, err := plan.OSControlPlane(config.ReleaseNamespacedName.Name, config.OS.Image, config.OS.Version, config.ReleaseVersion, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeClient.Create(ctx, cpPlan)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
	})

	It("does not wait when the wait is switched off", func() {
		reconciler.PrePullWait = 0

		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(order).To(ContainElement(cpPlanName))
	})

	It("reads the setting of the wait", func() {
		for value, want := range map[string]time.Duration{
			"": reconcilers.DefaultPrePullWait, " ": reconcilers.DefaultPrePullWait,
			"0": 0, "0s": 0, "15m": 15 * time.Minute, " 90s ": 90 * time.Second,
		} {
			d, err := reconcilers.ParsePrePullWait(value)
			Expect(err).NotTo(HaveOccurred(), value)
			Expect(d).To(Equal(want), value)
		}
		for _, value := range []string{"-1m", "15", "soon"} {
			_, err := reconcilers.ParsePrePullWait(value)
			Expect(err).To(HaveOccurred(), value)
		}
	})
})
