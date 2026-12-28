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

package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
)

// C71 (L68/L69 F2) with the Release controller and the API server of envtest: the Kubernetes phase of an upgrade
// waits for a worker whose RKE2 is stopped. With spec.kubernetesNodeTimeout the phase fails once the limit is
// reached, the Release is Failed (and so editable), the chart phase does not start, a retry on request waits again,
// and the node coming back completes the upgrade without a request.
var _ = Describe("Kubernetes phase time limit (C71)", Ordered, func() {
	const (
		releaseName = "c71-kubernetes-limit"
		namespace   = "default"
		k8sVersion  = "v1.33.0"
		limit       = 10 * time.Minute
		worker      = "c71-w1"
	)
	nn := types.NamespacedName{Name: releaseName, Namespace: namespace}
	nodeNames := []string{"c71-cp1", worker}
	var (
		bg         context.Context
		clock      time.Time
		chartCalls int
		reconciler *ReleaseReconciler
	)

	setNode := func(name string, ready bool) {
		node := &corev1.Node{}
		Expect(k8sClient.Get(bg, types.NamespacedName{Name: name}, node)).To(Succeed())
		status := corev1.ConditionTrue
		if !ready {
			status = corev1.ConditionUnknown
		}
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, Reason: "C71",
			LastHeartbeatTime: metav1.Now(), LastTransitionTime: metav1.Now()}}
		node.Status.NodeInfo.KubeletVersion = k8sVersion
		Expect(k8sClient.Status().Update(bg, node)).To(Succeed())
	}

	reconcileOnce := func() *lifecyclev1alpha1.Release {
		_, err := reconciler.Reconcile(bg, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		release := &lifecyclev1alpha1.Release{}
		Expect(k8sClient.Get(bg, nn, release)).To(Succeed())
		return release
	}

	condition := func(release *lifecyclev1alpha1.Release, conditionType string) *metav1.Condition {
		c := apimeta.FindStatusCondition(release.Status.Conditions, conditionType)
		Expect(c).NotTo(BeNil(), conditionType)
		return c
	}

	BeforeAll(func() {
		bg = context.Background()
		clock = time.Date(2026, 12, 28, 5, 35, 42, 0, time.UTC)

		for i, name := range nodeNames {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name}}}
			if i == 0 {
				node.Labels["node-role.kubernetes.io/control-plane"] = "true"
			}
			Expect(k8sClient.Create(bg, node)).To(Succeed())
			setNode(name, name != worker)
		}

		release := &lifecyclev1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: releaseName, Namespace: namespace},
			Spec: lifecyclev1alpha1.ReleaseSpec{
				Version:               "0.3.0",
				Registry:              "https://foo.bar.com",
				KubernetesNodeTimeout: &metav1.Duration{Duration: limit},
			},
		}
		Expect(k8sClient.Create(bg, release)).To(Succeed())
		Expect(k8sClient.Get(bg, nn, release)).To(Succeed())
		release.Status.ObservedGeneration = release.Generation
		setCondition(release, upgrade.PhaseLCM.ConditionType(), metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "LCM charts upgraded")
		initializePendingConditions(release, []upgrade.Phase{upgrade.PhaseOS, upgrade.PhaseKubernetes, upgrade.PhaseHelmCharts})
		Expect(k8sClient.Status().Update(bg, release)).To(Succeed())

		packaged := testutil.NewMockPackagedComponentsHandler()
		packaged.ReconcileAvailabilityFn = func(context.Context, string, *reconcilers.PackagedComponentsSnapshot) (*upgrade.PhaseStatus, error) {
			return &upgrade.PhaseStatus{State: lifecyclev1alpha1.K8sPackagedComponentsAvailable}, nil
		}
		// The API server of envtest has no SUC Plans: all nodes run the version, so the phase creates none and
		// only looks whether one exists.
		kubernetes := reconcilers.NewKubernetesReconciler(noPlansClient{k8sClient}, testutil.NewMockPlanReconciler(), packaged)
		kubernetes.Now = func() time.Time { return clock }

		reconciler = &ReleaseReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			RetrieveManifest: func(context.Context, string, string) (*resolver.ResolvedManifest, error) {
				return &resolver.ResolvedManifest{CorePlatform: &core.ReleaseManifest{Components: core.Components{
					OperatingSystem: &core.OperatingSystem{Image: core.Image{Base: "registry.example.com/os:1.0.0"}},
					Kubernetes:      &core.Kubernetes{Version: k8sVersion, Image: "registry.example.com/k8s"},
				}}}, nil
			},
			Pipeline: upgrade.NewPipeline(
				stubPhaseHandler{phase: upgrade.PhaseOS, status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded, Message: "OS upgraded"}},
				kubernetes,
				chartCounter{calls: &chartCalls},
			),
			HelmClient: testutil.NewMockHelmClient(),
		}
	})

	AfterAll(func() {
		deleteC71Release(bg, nn)
		for _, name := range nodeNames {
			Expect(client.IgnoreNotFound(k8sClient.Delete(bg, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}))).To(Succeed())
		}
	})

	It("waits within the limit, then fails the phase and the Release with the node, and starts nothing after it", func() {
		release := reconcileOnce()
		k8s := condition(release, lifecyclev1alpha1.ConditionKubernetesUpgraded)
		Expect(k8s.Reason).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		Expect(k8s.Message).To(HaveSuffix(": c71-w1 (not ready)"))

		clock = clock.Add(limit)
		release = reconcileOnce()
		k8s = condition(release, lifecyclev1alpha1.ConditionKubernetesUpgraded)
		Expect(k8s.Status).To(Equal(metav1.ConditionFalse))
		Expect(k8s.Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed))
		Expect(k8s.Message).To(ContainSubstring("waited longer than its limit of 10m0s (kubernetesNodeTimeout) for: c71-w1 (not ready; waited for since 2026-12-28T05:35:42Z)"))
		applied := condition(release, lifecyclev1alpha1.ConditionApplied)
		Expect(applied.Status).To(Equal(metav1.ConditionFalse))
		Expect(applied.Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed), "a failed Release can be edited (webhook) and retried")
		Expect(chartCalls).To(BeZero(), "the chart phase does not start while the Kubernetes phase has failed")

		w1 := &corev1.Node{}
		Expect(k8sClient.Get(bg, types.NamespacedName{Name: worker}, w1)).To(Succeed())
		Expect(w1.Spec.Unschedulable).To(BeFalse(), "the node is left as it is")

		clock = clock.Add(5 * time.Minute)
		release = reconcileOnce()
		Expect(condition(release, lifecyclev1alpha1.ConditionKubernetesUpgraded).Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed))
		Expect(chartCalls).To(BeZero())
	})

	It("waits another full limit after a retry on request", func() {
		release := &lifecyclev1alpha1.Release{}
		Expect(k8sClient.Get(bg, nn, release)).To(Succeed())
		patch := client.MergeFrom(release.DeepCopy())
		release.Annotations = map[string]string{lifecyclev1alpha1.RetryRequestedAnnotation: "2026-12-28T05:51:00Z"}
		Expect(k8sClient.Patch(bg, release, patch)).To(Succeed())

		release = reconcileOnce()
		k8s := condition(release, lifecyclev1alpha1.ConditionKubernetesUpgraded)
		Expect(k8s.Reason).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		Expect(condition(release, lifecyclev1alpha1.ConditionApplied).Reason).To(Equal(lifecyclev1alpha1.UpgradeInProgress))

		clock = clock.Add(limit)
		release = reconcileOnce()
		k8s = condition(release, lifecyclev1alpha1.ConditionKubernetesUpgraded)
		Expect(k8s.Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed))
		Expect(k8s.Message).To(ContainSubstring("waited for since 2026-12-28T05:50:42Z"))
		Expect(chartCalls).To(BeZero())
	})

	It("goes on without a request when the node comes back, and the upgrade completes", func() {
		setNode(worker, true)
		release := reconcileOnce()
		Expect(condition(release, lifecyclev1alpha1.ConditionKubernetesUpgraded).Status).To(Equal(metav1.ConditionTrue))
		Expect(chartCalls).To(Equal(1), "the chart phase starts")
		Expect(condition(release, lifecyclev1alpha1.ConditionApplied).Status).To(Equal(metav1.ConditionTrue))

		w1 := &corev1.Node{}
		Expect(k8sClient.Get(bg, types.NamespacedName{Name: worker}, w1)).To(Succeed())
		Expect(w1.Annotations).NotTo(HaveKey(reconcilers.KubernetesWaitAnnotation))
	})
})

// chartCounter is the chart phase: it succeeds and counts how often the pipeline ran it.
type chartCounter struct{ calls *int }

func (c chartCounter) Phase() upgrade.Phase { return upgrade.PhaseHelmCharts }

func (c chartCounter) Reconcile(context.Context, *upgrade.Config) (*upgrade.PhaseStatus, error) {
	*c.calls++
	return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded, Message: "charts upgraded"}, nil
}

// noPlansClient answers that no SUC Plan exists.
type noPlansClient struct{ client.Client }

func (c noPlansClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*upgradecattlev1.Plan); ok {
		return apierrors.NewNotFound(upgradecattlev1.Resource("plans"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func deleteC71Release(ctx context.Context, nn types.NamespacedName) {
	release := &lifecyclev1alpha1.Release{}
	if err := k8sClient.Get(ctx, nn, release); err == nil {
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())
	}
}
