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

	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/helm"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The version of a Release is applied and the Release is edited: only the configuration of its charts can differ.
// The chart whose configuration changed is brought to it, and nothing else is touched.
var _ = Describe("HelmReconciler, for a change of the component configuration alone", func() {
	const (
		changedChart = "changed"
		otherChart   = "other"
		changedJob   = "helm-install-changed"
		otherJob     = "helm-install-other"
	)

	var (
		ctx        context.Context
		reconciler *reconcilers.HelmReconciler
		fakeClient client.Client
		mockHelm   *testutil.MockHelmClient
	)

	// componentsOnly returns the config of a Release whose version is applied, with the given values for the first
	// chart. The second chart is not configured by the Release.
	componentsOnly := func(values string) *upgrade.Config {
		first := &upgrade.HelmChartConfig{Chart: testutil.NewTestHelmChart(changedChart, testChartVersion)}
		if values != "" {
			first.RuntimeConfig.Values = &apiextensionsv1.JSON{Raw: []byte(values)}
		}

		config := testutil.NewTestConfig(testutil.WithHelmCharts(upgrade.PhaseHelmCharts, []*upgrade.HelmChartConfig{
			first,
			{Chart: testutil.NewTestHelmChart(otherChart, testChartVersion)},
		}))
		config.ComponentsOnly = true
		return config
	}

	// installed creates the HelmChart resource of a chart at the given version with a completed Job.
	installed := func(name, version, jobName string) *helmv1.HelmChart {
		GinkgoHelper()

		helmChart := testutil.NewTestHelmChartCR(name, reconcilers.HelmChartNamespace, version)
		helmChart.Status.JobName = jobName
		Expect(fakeClient.Create(ctx, helmChart)).To(Succeed())
		Expect(fakeClient.Create(ctx, testutil.NewTestJob(jobName, reconcilers.HelmChartNamespace, true))).To(Succeed())
		return helmChart
	}

	get := func(name string) *helmv1.HelmChart {
		GinkgoHelper()

		helmChart := &helmv1.HelmChart{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: name, Namespace: reconcilers.HelmChartNamespace}, helmChart)).To(Succeed())
		return helmChart
	}

	exists := func(name string) bool {
		GinkgoHelper()

		err := fakeClient.Get(ctx, types.NamespacedName{Name: name, Namespace: reconcilers.HelmChartNamespace}, &helmv1.HelmChart{})
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			return false
		}
		return true
	}

	// replaceJob stands for the Helm Controller: it replaces the Job of a chart with one in the given state.
	replaceJob := func(name string, status batchv1.JobStatus) {
		GinkgoHelper()

		old := &batchv1.Job{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: name, Namespace: reconcilers.HelmChartNamespace}, old)).To(Succeed())
		Expect(fakeClient.Delete(ctx, old)).To(Succeed())

		job := testutil.NewTestJob(name, reconcilers.HelmChartNamespace, false)
		job.UID = types.UID(name + "-replacement")
		job.Status = status
		Expect(fakeClient.Create(ctx, job)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		mockHelm = testutil.NewMockHelmClient()
		mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
			return &helm.ReleaseInfo{ChartVersion: testChartVersion, Namespace: testNamespace, Config: map[string]any{}, Revisions: 1}, nil
		}
		reconciler = reconcilers.NewStandardHelmReconciler(fakeClient, mockHelm)
	})

	It("upgrades the chart whose values changed with them, and does not touch the other chart", func() {
		installed(changedChart, testChartVersion, changedJob)
		other := installed(otherChart, testChartVersion, otherJob)

		status, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))

		changed := get(changedChart)
		Expect(changed.Spec.Values.Raw).To(MatchJSON(`{"replicaCount":2}`))
		Expect(changed.Spec.Version).To(Equal(testChartVersion))

		Expect(get(otherChart).ResourceVersion).To(Equal(other.ResourceVersion))
		Expect(get(otherChart).Spec).To(Equal(other.Spec))
	})

	It("is done when the Job of the changed chart completes, and changes nothing when it is reconciled again", func() {
		installed(changedChart, testChartVersion, changedJob)
		installed(otherChart, testChartVersion, otherJob)
		config := componentsOnly(`{"replicaCount":2}`)

		_, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		replaceJob(changedJob, testutil.NewTestJob(changedJob, reconcilers.HelmChartNamespace, true).Status)
		updated := get(changedChart)

		for range 2 {
			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
			Expect(get(changedChart).ResourceVersion).To(Equal(updated.ResourceVersion))
		}
	})

	It("makes the Helm Controller retry a failed upgrade of the changed chart instead of uninstalling the chart", func() {
		installed(changedChart, testChartVersion, changedJob)
		installed(otherChart, testChartVersion, otherJob)

		_, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(get(changedChart).Spec.FailurePolicy).To(Equal(helmv1.FailurePolicyRetry))
		Expect(get(otherChart).Spec.FailurePolicy).To(BeEmpty())
	})

	It("replaces the failure policy reinstall, which the schema of the HelmChart resource fills in when none is stated", func() {
		helmChart := installed(changedChart, testChartVersion, changedJob)
		helmChart.Spec.FailurePolicy = helmv1.FailurePolicyReinstall
		Expect(fakeClient.Update(ctx, helmChart)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(get(changedChart).Spec.FailurePolicy).To(Equal(helmv1.FailurePolicyRetry))
	})

	It("keeps the failure policy abort, which is always a choice", func() {
		helmChart := installed(changedChart, testChartVersion, changedJob)
		helmChart.Spec.FailurePolicy = helmv1.FailurePolicyAbort
		Expect(fakeClient.Update(ctx, helmChart)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(get(changedChart).Spec.FailurePolicy).To(Equal(helmv1.FailurePolicyAbort))
	})

	It("updates the chart without the failure policy when the cluster does not accept that policy", func() {
		helmChart := testutil.NewTestHelmChartCR(changedChart, reconcilers.HelmChartNamespace, testChartVersion)
		helmChart.Spec.FailurePolicy = helmv1.FailurePolicyReinstall
		refused := 0
		strictClient := fake.NewClientBuilder().WithScheme(testutil.NewTestScheme()).WithObjects(helmChart).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if hc, ok := obj.(*helmv1.HelmChart); ok && hc.Spec.FailurePolicy == helmv1.FailurePolicyRetry {
						refused++
						return apierrors.NewInvalid(helmv1.SchemeGroupVersion.WithKind("HelmChart").GroupKind(), hc.Name, nil)
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()

		status, err := reconcilers.NewStandardHelmReconciler(strictClient, mockHelm).Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		Expect(refused).To(Equal(1))

		updated := &helmv1.HelmChart{}
		Expect(strictClient.Get(ctx, types.NamespacedName{Name: changedChart, Namespace: reconcilers.HelmChartNamespace}, updated)).To(Succeed())
		Expect(updated.Spec.Values.Raw).To(MatchJSON(`{"replicaCount":2}`))
		Expect(updated.Spec.FailurePolicy).To(Equal(helmv1.FailurePolicyReinstall))
	})

	It("does not set a failure policy when a chart is upgraded with a release", func() {
		installed(changedChart, testChartVersion, changedJob)
		config := componentsOnly(`{"replicaCount":2}`)
		config.ComponentsOnly = false

		_, err := reconciler.Reconcile(ctx, config)

		Expect(err).NotTo(HaveOccurred())
		Expect(get(changedChart).Spec.Values.Raw).To(MatchJSON(`{"replicaCount":2}`))
		Expect(get(changedChart).Spec.FailurePolicy).To(BeEmpty())
	})

	Context("when the chart does not accept the new values", func() {
		var config *upgrade.Config

		BeforeEach(func() {
			installed(changedChart, testChartVersion, changedJob)
			installed(otherChart, testChartVersion, otherJob)
			config = componentsOnly(`{"replicaCount":"many"}`)

			_, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())

			reconciler.JobFailure = func(_ context.Context, job *batchv1.Job) (int32, string) {
				Expect(job.Name).To(Equal(changedJob))
				return 0, "Error: UPGRADE FAILED: values don't meet the specifications of the schema"
			}
		})

		It("reports the failure with its reason after two failed attempts, although the Job is still retried", func() {
			replaceJob(changedJob, batchv1.JobStatus{Failed: 2, Active: 1})

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(Equal("Chart changed upgrade failed: 2 attempts of the Helm job have failed: " +
				"Error: UPGRADE FAILED: values don't meet the specifications of the schema"))
		})

		It("counts the restarts of the Job's container: the Helm Controller's pods restart it in place and the Job counts no failure", func() {
			replaceJob(changedJob, batchv1.JobStatus{Active: 1})
			reconciler.JobFailure = func(context.Context, *batchv1.Job) (int32, string) {
				return 4, "Error: UPGRADE FAILED: values don't meet the specifications of the schema"
			}

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(Equal("Chart changed upgrade failed: 4 attempts of the Helm job have failed: " +
				"Error: UPGRADE FAILED: values don't meet the specifications of the schema"))
		})

		It("waits while the Job's container has restarted once", func() {
			replaceJob(changedJob, batchv1.JobStatus{Active: 1})
			reconciler.JobFailure = func(context.Context, *batchv1.Job) (int32, string) { return 1, "Error: once" }

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		})

		It("reports the failure without a reason when the reason can not be read", func() {
			reconciler.JobFailure = nil
			replaceJob(changedJob, batchv1.JobStatus{Failed: 3})

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(Equal("Chart changed upgrade failed: 3 attempts of the Helm job have failed"))
		})

		It("waits after one failed attempt", func() {
			replaceJob(changedJob, batchv1.JobStatus{Failed: 1, Active: 1})

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		})

		It("stops at the failed chart when the phase is strict", func() {
			replaceJob(changedJob, batchv1.JobStatus{Failed: 2, Active: 1})
			strict := reconcilers.NewPriorityHelmReconciler(fakeClient, mockHelm)
			strict.JobFailure = reconciler.JobFailure
			config.HelmCharts[upgrade.PhasePriorityHelmCharts] = config.HelmCharts[upgrade.PhaseHelmCharts]

			status, err := strict.Reconcile(ctx, config)

			Expect(err).To(MatchError(ContainSubstring(`upgrading chart "changed": 2 attempts of the Helm job have failed: Error: UPGRADE FAILED`)))
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
		})

		It("succeeds when the values are corrected and the Job of the corrected values completes", func() {
			replaceJob(changedJob, batchv1.JobStatus{Failed: 2, Active: 1})
			status, err := reconciler.Reconcile(ctx, config)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))

			corrected := componentsOnly(`{"replicaCount":2}`)
			status, err = reconciler.Reconcile(ctx, corrected)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
			Expect(get(changedChart).Spec.Values.Raw).To(MatchJSON(`{"replicaCount":2}`))

			// The failing Job is still there until the Helm Controller replaces it: it does not count.
			status, err = reconciler.Reconcile(ctx, corrected)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))

			done := testutil.NewTestJob(changedJob, reconcilers.HelmChartNamespace, true)
			old := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: changedJob, Namespace: reconcilers.HelmChartNamespace}, old)).To(Succeed())
			Expect(fakeClient.Delete(ctx, old)).To(Succeed())
			done.UID = "corrected"
			Expect(fakeClient.Create(ctx, done)).To(Succeed())

			status, err = reconciler.Reconcile(ctx, corrected)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
		})

		// L68: an upgrade to a new release that also set a value the chart refused stayed in progress, and the
		// Release, which can not be edited while an upgrade is in progress, could not be corrected.
		It("reports the failure of a Job that is still retried when a chart is upgraded with a release as well", func() {
			const refused = "Error: UPGRADE FAILED: values don't meet the specifications of the schema: replicaCount: Invalid type"
			replaceJob(changedJob, batchv1.JobStatus{Active: 1})
			reconciler.JobFailure = func(context.Context, *batchv1.Job) (int32, string) { return 9, refused }
			config.ComponentsOnly = false

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(Equal("Chart changed upgrade failed: 9 attempts of the Helm job have failed: " + refused))
		})

		It("waits after one failed attempt when a chart is upgraded with a release", func() {
			replaceJob(changedJob, batchv1.JobStatus{Failed: 1, Active: 1})
			reconciler.JobFailure = func(context.Context, *batchv1.Job) (int32, string) { return 1, "Error: once" }
			config.ComponentsOnly = false

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		})
	})

	Context("when the API server refuses what the chart renders from the new values", func() {
		const refusal = `Upgrade "changed" failed: Deployment.apps "changed" is invalid: metadata.labels: Invalid value`

		// failedRelease is what Helm keeps after such an upgrade: a failed revision with the values it was tried with.
		failedRelease := func(config map[string]any) {
			mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
				return &helm.ReleaseInfo{ChartVersion: testChartVersion, Namespace: testNamespace, Config: config, Revisions: 7,
					Status: "failed", Description: refusal}, nil
			}
		}

		BeforeEach(func() {
			installed(changedChart, testChartVersion, changedJob)
			installed(otherChart, testChartVersion, otherJob)

			_, err := reconciler.Reconcile(ctx, componentsOnly(`{"podLabels":{"not a key!":"x"}}`))
			Expect(err).NotTo(HaveOccurred())
		})

		It("reports the failure that Helm recorded, although the Job of the Helm Controller completes without an error", func() {
			// With the failure policy retry the job image ends with exit 0 after a failed "helm upgrade".
			replaceJob(changedJob, testutil.NewTestJob(changedJob, reconcilers.HelmChartNamespace, true).Status)
			failedRelease(map[string]any{"podLabels": map[string]any{"not a key!": "x"}})

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"podLabels":{"not a key!":"x"}}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(Equal("Chart changed upgrade failed: Helm recorded revision 7 of the release as failed: " + refusal))
		})

		It("reports it as well while the Job, which is started again and again, is running", func() {
			replaceJob(changedJob, batchv1.JobStatus{Active: 1})
			failedRelease(map[string]any{"podLabels": map[string]any{"not a key!": "x"}})

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"podLabels":{"not a key!":"x"}}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
		})

		It("waits for the Job of corrected values: the failed revision is the attempt before the correction", func() {
			failedRelease(map[string]any{"podLabels": map[string]any{"not a key!": "x"}})
			corrected := componentsOnly(`{"podLabels":{"key":"x"}}`)

			status, err := reconciler.Reconcile(ctx, corrected)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
			Expect(get(changedChart).Spec.Values.Raw).To(MatchJSON(`{"podLabels":{"key":"x"}}`))

			status, err = reconciler.Reconcile(ctx, corrected)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		})

		It("does not look at what Helm recorded when a chart is upgraded with a release", func() {
			replaceJob(changedJob, testutil.NewTestJob(changedJob, reconcilers.HelmChartNamespace, true).Status)
			failedRelease(map[string]any{"podLabels": map[string]any{"not a key!": "x"}})
			config := componentsOnly(`{"podLabels":{"not a key!":"x"}}`)
			config.ComponentsOnly = false

			status, err := reconciler.Reconcile(ctx, config)

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
		})
	})

	It("adds the reason to a chart whose Job has failed for good, also when a chart is upgraded with a release", func() {
		helmChart := testutil.NewTestHelmChartCR(changedChart, reconcilers.HelmChartNamespace, testChartVersion)
		helmChart.Status.JobName = changedJob
		Expect(fakeClient.Create(ctx, helmChart)).To(Succeed())
		job := testutil.NewTestJob(changedJob, reconcilers.HelmChartNamespace, false)
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
		Expect(fakeClient.Create(ctx, job)).To(Succeed())
		reconciler.JobFailure = func(context.Context, *batchv1.Job) (int32, string) { return 6, "Error: chart not found" }

		config := componentsOnly("")
		config.ComponentsOnly = false
		status, err := reconciler.Reconcile(ctx, config)

		Expect(err).NotTo(HaveOccurred())
		Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
		Expect(status.Message).To(Equal("Chart changed upgrade failed: Error: chart not found"))
	})

	Context("when a chart is not at the version of the release", func() {
		It("leaves a chart that the Release does not configure as it is", func() {
			installed(changedChart, testChartVersion, changedJob)
			other := installed(otherChart, "0.9.0", otherJob)

			_, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))
			Expect(err).NotTo(HaveOccurred())
			replaceJob(changedJob, testutil.NewTestJob(changedJob, reconcilers.HelmChartNamespace, true).Status)

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
			Expect(get(otherChart).ResourceVersion).To(Equal(other.ResourceVersion))
			Expect(get(otherChart).Spec.Version).To(Equal("0.9.0"))
		})

		It("does not change the version of a chart that the Release configures, and says so", func() {
			before := installed(changedChart, "0.9.0", changedJob)
			installed(otherChart, testChartVersion, otherJob)

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(Equal("Chart changed upgrade failed: the chart is installed at version 0.9.0 and the release has " +
				"version 1.0.0: its configuration is not changed without an upgrade of the chart"))
			Expect(get(changedChart).ResourceVersion).To(Equal(before.ResourceVersion))
		})
	})

	Context("when a chart is installed without a HelmChart resource", func() {
		It("creates no HelmChart resource for a chart that the Release does not configure", func() {
			status, err := reconciler.Reconcile(ctx, componentsOnly(""))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
			Expect(exists(changedChart)).To(BeFalse())
			Expect(exists(otherChart)).To(BeFalse())
		})

		It("creates no HelmChart resource when the chart is installed with the values of the Release already", func() {
			mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
				return &helm.ReleaseInfo{ChartVersion: testChartVersion, Namespace: testNamespace,
					Config: map[string]any{"replicaCount": 2, "kept": "value"}}, nil
			}

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeSucceeded))
			Expect(exists(changedChart)).To(BeFalse())
		})

		It("creates the HelmChart resource of the configured chart at the installed version, with the installed values kept", func() {
			mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
				return &helm.ReleaseInfo{ChartVersion: testChartVersion, Namespace: "chart-namespace", Config: map[string]any{"kept": "value"}}, nil
			}

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))

			created := get(changedChart)
			Expect(created.Spec.Version).To(Equal(testChartVersion))
			Expect(created.Spec.TargetNamespace).To(Equal("chart-namespace"))
			Expect(created.Spec.Values.Raw).To(MatchJSON(`{"replicaCount":2}`))
			Expect(created.Spec.ValuesContent).To(MatchYAML("kept: value\n"))
			Expect(created.Spec.FailurePolicy).To(Equal(helmv1.FailurePolicyRetry))
			Expect(exists(otherChart)).To(BeFalse())
		})

		It("does not install another version of a configured chart, and says so", func() {
			mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
				return &helm.ReleaseInfo{ChartVersion: "0.9.0", Namespace: testNamespace}, nil
			}

			status, err := reconciler.Reconcile(ctx, componentsOnly(`{"replicaCount":2}`))

			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeFailed))
			Expect(status.Message).To(ContainSubstring("installed at version 0.9.0"))
			Expect(exists(changedChart)).To(BeFalse())
		})
	})
})
