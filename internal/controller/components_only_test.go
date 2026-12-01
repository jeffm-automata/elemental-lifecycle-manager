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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
)

// recordingPhaseHandler is a phase that returns the status it is given and records the configs it was run with.
type recordingPhaseHandler struct {
	phase   upgrade.Phase
	status  *upgrade.PhaseStatus
	configs *[]upgrade.Config
}

func (h recordingPhaseHandler) Phase() upgrade.Phase {
	return h.phase
}

func (h recordingPhaseHandler) Reconcile(_ context.Context, config *upgrade.Config) (*upgrade.PhaseStatus, error) {
	*h.configs = append(*h.configs, *config)
	return h.status, nil
}

const emptyCoreManifest = "components:\n  helm:\n    charts: []\n"

func componentsTestManifest(context.Context, string, string) (*resolver.ResolvedManifest, error) {
	return &resolver.ResolvedManifest{
		CorePlatform: &core.ReleaseManifest{
			Components: core.Components{
				OperatingSystem: &core.OperatingSystem{Image: core.Image{Base: "registry.example.com/os:1.1.0"}},
				Kubernetes:      &core.Kubernetes{Version: "v1.37.2+rke2r1", Image: "registry.example.com/k8s"},
				Helm: &api.Helm{
					Charts:       []*api.HelmChart{{Name: "Cert Manager", Chart: "cert-manager", Version: "v1.20.3", Repository: "jetstack"}},
					Repositories: []*api.HelmRepository{{Name: "jetstack", URL: "https://charts.example.com"}},
				},
			},
		},
	}, nil
}

// A Release whose version is applied is edited: the configuration of a component (the values of a Helm chart)
// is changed, and the version is not. The charts are reconciled and no node is visited.
var _ = Describe("A change of the component configuration of an applied Release", func() {
	const (
		registry       = "registry.example.com/release"
		appliedVersion = "1.1.0"
	)

	var (
		testCtx    context.Context
		nn         types.NamespacedName
		reconciler *ReleaseReconciler

		lcm, priorityCharts, osPhase, kubernetes, charts []upgrade.Config
		chartsStatus                                     *upgrade.PhaseStatus
	)

	succeeded := func(message string) *upgrade.PhaseStatus {
		return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded, Message: message}
	}

	get := func() *lifecyclev1alpha1.Release {
		GinkgoHelper()

		release := &lifecyclev1alpha1.Release{}
		Expect(k8sClient.Get(testCtx, nn, release)).To(Succeed())
		return release
	}

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()

		result, err := reconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	condition := func(release *lifecyclev1alpha1.Release, conditionType string) *metav1.Condition {
		GinkgoHelper()

		cond := apimeta.FindStatusCondition(release.Status.Conditions, conditionType)
		Expect(cond).NotTo(BeNil(), "condition "+conditionType)
		return cond
	}

	setValues := func(values string) {
		GinkgoHelper()

		// A merge patch, as a user sends it: the typed client would also send an empty "valuesFrom", which the
		// schema of the Release does not accept without a secret reference.
		patch := []byte(`{"spec":{"componentConfiguration":{"helm":[{"chart":"cert-manager","values":` + values + `}]}}}`)
		release := &lifecyclev1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace}}
		Expect(k8sClient.Patch(testCtx, release, client.RawPatch(types.MergePatchType, patch))).To(Succeed())
	}

	BeforeEach(func() {
		testCtx = context.Background()
		nn = types.NamespacedName{Name: "components-only", Namespace: "default"}
		lcm, priorityCharts, osPhase, kubernetes, charts = nil, nil, nil, nil, nil
		chartsStatus = succeeded("All 1 Helm charts upgraded successfully (0 skipped)")

		By("creating a Release whose version is applied")
		release := &lifecyclev1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec:       lifecyclev1alpha1.ReleaseSpec{Version: appliedVersion, Registry: registry},
		}
		Expect(k8sClient.Create(testCtx, release)).To(Succeed())

		release.Status.Version = appliedVersion
		release.Status.ObservedGeneration = release.Generation
		for _, conditionType := range []string{
			lifecyclev1alpha1.ConditionLCMUpgraded, lifecyclev1alpha1.ConditionManifestResolved,
			lifecyclev1alpha1.ConditionPriorityHelmChartsUpgraded, lifecyclev1alpha1.ConditionOSUpgraded,
			lifecyclev1alpha1.ConditionKubernetesUpgraded, lifecyclev1alpha1.ConditionHelmChartsUpgraded,
			lifecyclev1alpha1.ConditionApplied,
		} {
			setCondition(release, conditionType, metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "done")
		}
		Expect(k8sClient.Status().Update(testCtx, release)).To(Succeed())

		reconciler = &ReleaseReconciler{
			Client:           k8sClient,
			Scheme:           k8sClient.Scheme(),
			RetrieveManifest: componentsTestManifest,
			HelmClient:       testutil.NewMockHelmClient(),
			RawManifests: map[string][]byte{
				registry + ":" + appliedVersion: []byte(emptyCoreManifest),
			},
			AutoUpgradeHandler: recordingPhaseHandler{phase: upgrade.PhaseLCM, status: succeeded("LCM charts are up to date"), configs: &lcm},
		}
	})

	JustBeforeEach(func() {
		reconciler.Pipeline = upgrade.NewPipeline(
			recordingPhaseHandler{phase: upgrade.PhasePriorityHelmCharts, status: upgrade.PhasePriorityHelmCharts.SkippedStatus(), configs: &priorityCharts},
			recordingPhaseHandler{phase: upgrade.PhaseOS, status: succeeded("OS upgraded"), configs: &osPhase},
			recordingPhaseHandler{phase: upgrade.PhaseKubernetes, status: succeeded("Kubernetes upgraded"), configs: &kubernetes},
			recordingPhaseHandler{phase: upgrade.PhaseHelmCharts, status: chartsStatus, configs: &charts},
		)
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(testCtx, get())).To(Succeed())

		cache := &corev1.ConfigMap{}
		if err := k8sClient.Get(testCtx, types.NamespacedName{Name: "release-manifest-cache", Namespace: nn.Namespace}, cache); err == nil {
			Expect(k8sClient.Delete(testCtx, cache)).To(Succeed())
		}
	})

	It("marks the node phases as having nothing to do and the others as pending, before anything runs", func() {
		setValues(`{"replicaCount":2}`)

		reconcileOnce()

		release := get()
		Expect(release.Status.ObservedGeneration).To(Equal(release.Generation))
		Expect(release.Status.Version).To(Equal(appliedVersion))

		for _, conditionType := range []string{lifecyclev1alpha1.ConditionOSUpgraded, lifecyclev1alpha1.ConditionKubernetesUpgraded} {
			cond := condition(release, conditionType)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(lifecyclev1alpha1.VersionApplied))
			Expect(cond.Message).To(Equal("Version 1.1.0 is applied: only the configuration of the release components is reconciled, no node is upgraded"))
		}
		for _, conditionType := range []string{lifecyclev1alpha1.ConditionLCMUpgraded, lifecyclev1alpha1.ConditionPriorityHelmChartsUpgraded,
			lifecyclev1alpha1.ConditionHelmChartsUpgraded, lifecyclev1alpha1.ConditionApplied} {
			cond := condition(release, conditionType)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(lifecyclev1alpha1.UpgradePending))
		}

		Expect(lcm).To(BeEmpty())
		Expect(charts).To(BeEmpty())
	})

	It("reconciles the charts with the new values and runs neither the OS nor the Kubernetes phase", func() {
		setValues(`{"replicaCount":2}`)

		reconcileOnce()
		result := reconcileOnce()

		Expect(result.RequeueAfter).To(BeZero())
		Expect(osPhase).To(BeEmpty())
		Expect(kubernetes).To(BeEmpty())

		Expect(lcm).To(HaveLen(1))
		Expect(lcm[0].ComponentsOnly).To(BeTrue())
		Expect(priorityCharts).To(HaveLen(1))
		Expect(charts).To(HaveLen(1))
		Expect(charts[0].ComponentsOnly).To(BeTrue())
		Expect(charts[0].ReleaseVersion).To(Equal(appliedVersion))

		release := get()
		applied := condition(release, lifecyclev1alpha1.ConditionApplied)
		Expect(applied.Status).To(Equal(metav1.ConditionTrue))
		Expect(release.Status.Version).To(Equal(appliedVersion))
		Expect(condition(release, lifecyclev1alpha1.ConditionOSUpgraded).Reason).To(Equal(lifecyclev1alpha1.VersionApplied))
		Expect(condition(release, lifecyclev1alpha1.ConditionHelmChartsUpgraded).Reason).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
	})

	It("stays with the charts when it is reconciled again, and by a process that has just started", func() {
		setValues(`{"replicaCount":2}`)
		reconcileOnce()
		reconcileOnce()

		restarted := *reconciler
		reconciler = &restarted
		reconcileOnce()
		reconcileOnce()

		Expect(osPhase).To(BeEmpty())
		Expect(kubernetes).To(BeEmpty())
		Expect(charts).To(HaveLen(3))
		for _, config := range charts {
			Expect(config.ComponentsOnly).To(BeTrue())
		}
		Expect(condition(get(), lifecyclev1alpha1.ConditionApplied).Status).To(Equal(metav1.ConditionTrue))
	})

	Context("when a chart does not accept its new values", func() {
		BeforeEach(func() {
			chartsStatus = &upgrade.PhaseStatus{
				State:   lifecyclev1alpha1.UpgradeFailed,
				Message: "Chart cert-manager upgrade failed: 2 attempts of the Helm job have failed: Error: UPGRADE FAILED: got string, want integer",
			}
		})

		It("reports the failed condition with the reason, visits no node, and looks again", func() {
			setValues(`{"replicaCount":"many"}`)

			reconcileOnce()
			result := reconcileOnce()

			Expect(result.RequeueAfter).To(Equal(requeueInterval))
			Expect(osPhase).To(BeEmpty())
			Expect(kubernetes).To(BeEmpty())

			release := get()
			chartsCond := condition(release, lifecyclev1alpha1.ConditionHelmChartsUpgraded)
			Expect(chartsCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(chartsCond.Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(chartsCond.Message).To(ContainSubstring("got string, want integer"))

			applied := condition(release, lifecyclev1alpha1.ConditionApplied)
			Expect(applied.Status).To(Equal(metav1.ConditionFalse))
			Expect(applied.Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(applied.Message).To(Equal("HelmChartsUpgraded failed"))
			Expect(release.Status.Version).To(Equal(appliedVersion))
		})

		It("is applied once the values are corrected", func() {
			setValues(`{"replicaCount":"many"}`)
			reconcileOnce()
			reconcileOnce()
			Expect(condition(get(), lifecyclev1alpha1.ConditionApplied).Reason).To(Equal(lifecyclev1alpha1.UpgradeFailed))

			setValues(`{"replicaCount":2}`)
			reconciler.Pipeline = upgrade.NewPipeline(
				recordingPhaseHandler{phase: upgrade.PhaseOS, status: succeeded("OS upgraded"), configs: &osPhase},
				recordingPhaseHandler{phase: upgrade.PhaseKubernetes, status: succeeded("Kubernetes upgraded"), configs: &kubernetes},
				recordingPhaseHandler{phase: upgrade.PhaseHelmCharts, status: succeeded("All 1 Helm charts upgraded successfully (0 skipped)"), configs: &charts},
			)
			reconcileOnce()
			reconcileOnce()

			Expect(osPhase).To(BeEmpty())
			Expect(kubernetes).To(BeEmpty())
			release := get()
			Expect(condition(release, lifecyclev1alpha1.ConditionApplied).Status).To(Equal(metav1.ConditionTrue))
			Expect(release.Status.Version).To(Equal(appliedVersion))
		})
	})

	It("runs every phase for a Release whose version was never applied", func() {
		release := get()
		release.Status.Version = ""
		Expect(k8sClient.Status().Update(testCtx, release)).To(Succeed())
		setValues(`{"replicaCount":2}`)

		reconcileOnce()
		reconcileOnce()

		Expect(osPhase).To(HaveLen(1))
		Expect(osPhase[0].ComponentsOnly).To(BeFalse())
		Expect(kubernetes).To(HaveLen(1))
		Expect(charts).To(HaveLen(1))
		Expect(charts[0].ComponentsOnly).To(BeFalse())
	})

	It("runs every phase when an applied Release is reconciled again without a change", func() {
		// Nothing was edited: the conditions are those of the upgrade that applied the version.
		reconcileOnce()

		Expect(osPhase).To(HaveLen(1))
		Expect(osPhase[0].ComponentsOnly).To(BeFalse())
		Expect(kubernetes).To(HaveLen(1))
	})
})

// With one pass per node the controller settles the plans of other versions before it starts anything. A change
// of the component configuration starts nothing on a node, so it neither waits for such a plan nor deletes one.
var _ = Describe("A change of the component configuration, with one pass per node and a plan of another version", func() {
	It("reconciles the charts and leaves the plan alone", func() {
		const releaseName = "platform"
		testCtx := context.Background()

		release := &lifecyclev1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: releaseName},
			Spec:       lifecyclev1alpha1.ReleaseSpec{Version: "1.1.0", Registry: "registry.example.com/release", DisableDrain: true},
			Status:     lifecyclev1alpha1.ReleaseStatus{Version: "1.1.0"},
		}
		phases := []upgrade.Phase{upgrade.PhaseOS, upgrade.PhaseKubernetes, upgrade.PhaseHelmCharts}
		setCondition(release, upgrade.PhaseLCM.ConditionType(), metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "LCM charts upgraded")
		markNodePhasesApplied(release, phases)
		initializePendingConditions(release, phases)

		busy := &upgradecattlev1.Plan{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "elemental-os-worker-1-0-0",
				Namespace: plan.Namespace,
				Labels: map[string]string{
					lifecyclev1alpha1.ReleaseNameLabel:    releaseName,
					lifecyclev1alpha1.ReleaseVersionLabel: "1-0-0",
				},
			},
			Status: upgradecattlev1.PlanStatus{
				Applying:   []string{"worker3"},
				Conditions: []genericcondition.GenericCondition{{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: "SyncJob"}},
			},
		}
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "apply-on-worker3", Namespace: plan.Namespace,
			Labels: map[string]string{upgradeapi.LabelPlan: busy.Name}}}

		fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), release, busy, job)

		var osPhase, charts []upgrade.Config
		reconciler := &ReleaseReconciler{
			Client:           fakeClient,
			Scheme:           fakeClient.Scheme(),
			RetrieveManifest: componentsTestManifest,
			HelmClient:       testutil.NewMockHelmClient(),
			OnePassUpgrade:   true,
			Pipeline: upgrade.NewPipeline(
				recordingPhaseHandler{phase: upgrade.PhaseOS, status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded}, configs: &osPhase},
				recordingPhaseHandler{phase: upgrade.PhaseHelmCharts, status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded}, configs: &charts},
			),
		}

		_, err := reconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: types.NamespacedName{Name: releaseName}})
		Expect(err).NotTo(HaveOccurred())

		Expect(charts).To(HaveLen(1))
		Expect(charts[0].ComponentsOnly).To(BeTrue())
		Expect(osPhase).To(BeEmpty())
		Expect(fakeClient.Get(testCtx, types.NamespacedName{Namespace: plan.Namespace, Name: busy.Name}, &upgradecattlev1.Plan{})).To(Succeed())

		updated := &lifecyclev1alpha1.Release{}
		Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: releaseName}, updated)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(updated.Status.Conditions, lifecyclev1alpha1.ConditionApplied)).To(BeTrue())
	})
})

// A change of the component configuration has failed, and the Release is then set to a later version. The upgrade to
// that version is an upgrade like any other: every phase runs, the node phases among them.
var _ = Describe("A later version after a failed change of the component configuration", func() {
	It("runs every phase and applies the version", func() {
		const releaseName = "platform"
		testCtx := context.Background()
		phases := []upgrade.Phase{upgrade.PhaseOS, upgrade.PhaseKubernetes, upgrade.PhaseHelmCharts}

		// The Release as the failed change left it, with the version changed since (a new generation).
		release := &lifecyclev1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: releaseName, Generation: 3},
			Spec:       lifecyclev1alpha1.ReleaseSpec{Version: "1.2.0", Registry: "registry.example.com/release", DisableDrain: true},
			Status:     lifecyclev1alpha1.ReleaseStatus{Version: "1.1.0", ObservedGeneration: 2},
		}
		setCondition(release, upgrade.PhaseLCM.ConditionType(), metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "LCM charts upgraded")
		markNodePhasesApplied(release, phases)
		setCondition(release, lifecyclev1alpha1.ConditionHelmChartsUpgraded, metav1.ConditionFalse, lifecyclev1alpha1.UpgradeFailed, "Chart cert-manager upgrade failed")
		setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse, lifecyclev1alpha1.UpgradeFailed, "HelmChartsUpgraded failed")

		fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), release)

		var lcm, osPhase, kubernetes, charts []upgrade.Config
		done := &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded}
		reconciler := &ReleaseReconciler{
			Client:             fakeClient,
			Scheme:             fakeClient.Scheme(),
			RetrieveManifest:   componentsTestManifest,
			HelmClient:         testutil.NewMockHelmClient(),
			RawManifests:       map[string][]byte{"registry.example.com/release:1.2.0": []byte(emptyCoreManifest)},
			AutoUpgradeHandler: recordingPhaseHandler{phase: upgrade.PhaseLCM, status: done, configs: &lcm},
			Pipeline: upgrade.NewPipeline(
				recordingPhaseHandler{phase: upgrade.PhaseOS, status: done, configs: &osPhase},
				recordingPhaseHandler{phase: upgrade.PhaseKubernetes, status: done, configs: &kubernetes},
				recordingPhaseHandler{phase: upgrade.PhaseHelmCharts, status: done, configs: &charts},
			),
		}
		request := reconcile.Request{NamespacedName: types.NamespacedName{Name: releaseName}}

		_, err := reconciler.Reconcile(testCtx, request)
		Expect(err).NotTo(HaveOccurred())

		updated := &lifecyclev1alpha1.Release{}
		Expect(fakeClient.Get(testCtx, request.NamespacedName, updated)).To(Succeed())
		Expect(updated.Generation).To(Equal(int64(3)))
		Expect(updated.Status.ObservedGeneration).To(Equal(int64(3)))
		for _, conditionType := range []string{lifecyclev1alpha1.ConditionOSUpgraded, lifecyclev1alpha1.ConditionKubernetesUpgraded} {
			cond := apimeta.FindStatusCondition(updated.Status.Conditions, conditionType)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(lifecyclev1alpha1.UpgradePending))
		}

		_, err = reconciler.Reconcile(testCtx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(lcm).To(HaveLen(1))
		Expect(lcm[0].ComponentsOnly).To(BeFalse())
		Expect(osPhase).To(HaveLen(1))
		Expect(osPhase[0].ComponentsOnly).To(BeFalse())
		Expect(osPhase[0].ReleaseVersion).To(Equal("1.2.0"))
		Expect(kubernetes).To(HaveLen(1))
		Expect(charts).To(HaveLen(1))

		Expect(fakeClient.Get(testCtx, request.NamespacedName, updated)).To(Succeed())
		Expect(apimeta.IsStatusConditionTrue(updated.Status.Conditions, lifecyclev1alpha1.ConditionApplied)).To(BeTrue())
		Expect(apimeta.FindStatusCondition(updated.Status.Conditions, lifecyclev1alpha1.ConditionOSUpgraded).Reason).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
		Expect(updated.Status.Version).To(Equal("1.2.0"))
	})
})
