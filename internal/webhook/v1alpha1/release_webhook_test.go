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

package v1alpha1

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	// +kubebuilder:scaffold:imports

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	testNamespace        = "default"
	testRegistry         = "registry.example.com"
	testReleaseName      = "release"
	testReleaseVersion   = "0.5.0"
	updateReleaseVersion = "1.0.1"
	testChartName        = "test-chart"
	existingSecretName   = "existing-secret"
)

var _ = Describe("Release Webhook", Ordered, func() {
	BeforeAll(func() {
		existingSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      existingSecretName,
				Namespace: reconcilers.HelmChartNamespace,
			},
			Data: map[string][]byte{
				"values.yaml": []byte("foo: bar"), // nolint:goconst
			},
		}
		Expect(k8sClient.Create(ctx, existingSecret)).To(Succeed())
	})

	Context("When creating Release under Validating Webhook", func() {
		It("Should be denied if registry is not specified", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReleaseName,
					Namespace: testNamespace,
				},
			}

			err := k8sClient.Create(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("release registry is required")))
		})

		It("Should be denied if release version is not specified", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReleaseName,
					Namespace: testNamespace,
				},
				Spec: lifecyclev1alpha1.ReleaseSpec{
					Registry: testRegistry,
				},
			}

			err := k8sClient.Create(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("release version is required")))
		})

		It("Should be denied if release version is not in semantic format", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReleaseName,
					Namespace: testNamespace,
				},
				Spec: lifecyclev1alpha1.ReleaseSpec{
					Registry: testRegistry,
					Version:  "v1",
				},
			}

			err := k8sClient.Create(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("\"v1\" is not a semantic version")))
		})

		It("Should be denied if ComponentConfig references a missing secret", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReleaseName,
					Namespace: testNamespace,
				},
				Spec: lifecyclev1alpha1.ReleaseSpec{
					Registry: testRegistry,
					Version:  testReleaseVersion,
					ComponentConfig: &lifecyclev1alpha1.ComponentConfig{
						Helm: []lifecyclev1alpha1.ChartConfig{
							{
								Chart: testChartName,
								ValuesFrom: lifecyclev1alpha1.ChartValuesFrom{
									SecretRef: &lifecyclev1alpha1.SecretValueSource{
										Name: "missing-secret",
										Keys: []string{"values.yaml"},
									},
								},
							},
						},
					},
				},
			}

			err := k8sClient.Create(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("chart \"test-chart\" references a \"missing-secret\" secret that is missing from the \"kube-system\" namespace")))
		})

		It("Should be denied if ComponentConfig references a missing secret key", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReleaseName,
					Namespace: testNamespace,
				},
				Spec: lifecyclev1alpha1.ReleaseSpec{
					Registry: testRegistry,
					Version:  testReleaseVersion,
					ComponentConfig: &lifecyclev1alpha1.ComponentConfig{
						Helm: []lifecyclev1alpha1.ChartConfig{
							{
								Chart: testChartName,
								ValuesFrom: lifecyclev1alpha1.ChartValuesFrom{
									SecretRef: &lifecyclev1alpha1.SecretValueSource{
										Name: existingSecretName,
										Keys: []string{"valeus.yaml"},
									},
								},
							},
						},
					},
				},
			}

			err := k8sClient.Create(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("chart \"test-chart\" references a \"valeus.yaml\" key that is missing from the \"existing-secret\" secret")))
		})

		It("Should admit if all fields are defined correctly", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReleaseName,
					Namespace: testNamespace,
				},
				Spec: lifecyclev1alpha1.ReleaseSpec{
					Registry: testRegistry,
					Version:  testReleaseVersion,
					ComponentConfig: &lifecyclev1alpha1.ComponentConfig{
						Helm: []lifecyclev1alpha1.ChartConfig{
							{
								Chart: testChartName,
								ValuesFrom: lifecyclev1alpha1.ChartValuesFrom{
									SecretRef: &lifecyclev1alpha1.SecretValueSource{
										Name: existingSecretName,
										Keys: []string{"values.yaml"},
									},
								},
							},
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, release)).To(Succeed())
		})

		It("Should be denied if release already exists", func() {
			release := &lifecyclev1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "release2",
					Namespace: testNamespace,
				},
				Spec: lifecyclev1alpha1.ReleaseSpec{
					Registry: testRegistry,
					Version:  testReleaseVersion,
				},
			}

			err := k8sClient.Create(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("cannot create release release2. The cluster has an already created Release object: default/release")))
		})
	})

	Context("When updating Release under Validating Webhook", Ordered, func() {
		var release *lifecyclev1alpha1.Release

		BeforeEach(func() {
			release = &lifecyclev1alpha1.Release{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: testReleaseName, Namespace: testNamespace}, release)).To(Succeed())
		})

		It("Should be denied if release registry is not specified", func() {
			release.Spec.Registry = ""

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("release registry is required")))
		})

		It("Should be denied if release version is not specified", func() {
			release.Spec.Version = ""

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("release version is required")))
		})

		It("Should be denied when an upgrade is pending", func() {
			condition := metav1.Condition{Type: lifecyclev1alpha1.ConditionApplied, Status: metav1.ConditionFalse, Reason: lifecyclev1alpha1.UpgradePending}

			meta.SetStatusCondition(&release.Status.Conditions, condition)
			Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("cannot edit while upgrade is in \"Pending\" state")))
		})

		It("Should be denied when an upgrade is in progress", func() {
			condition := metav1.Condition{Type: lifecyclev1alpha1.ConditionApplied, Status: metav1.ConditionFalse, Reason: lifecyclev1alpha1.UpgradeInProgress}

			meta.SetStatusCondition(&release.Status.Conditions, condition)
			Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("cannot edit while upgrade is in \"InProgress\" state")))
		})

		It("Should pass if the last update has failed, but finished", func() {
			condition := metav1.Condition{Type: lifecyclev1alpha1.ConditionApplied, Status: metav1.ConditionFalse, Reason: lifecyclev1alpha1.UpgradeFailed}

			meta.SetStatusCondition(&release.Status.Conditions, condition)
			Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())

			Expect(k8sClient.Update(ctx, release)).To(Succeed())
		})

		It("Should be denied if release version is not in semantic format", func() {
			release.Spec.Version = "v1"

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("\"v1\" is not a semantic version")))
		})

		It("Should be denied if the new release version is the same as the last applied one", func() {
			release.Status.Version = "1.0.0"
			Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("new version must be greater than the currently applied one (\"1.0.0\")")))
		})

		It("Should be denied if the new release version is lower than the last applied one", func() {
			release.Spec.Version = "0.6.0"
			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("new version must be greater than the currently applied one (\"1.0.0\")")))
		})

		It("Should be denied if ComponentConfig references a missing secret", func() {
			release.Spec.Version = updateReleaseVersion
			release.Spec.ComponentConfig = &lifecyclev1alpha1.ComponentConfig{
				Helm: []lifecyclev1alpha1.ChartConfig{
					{
						Chart: testChartName,
						ValuesFrom: lifecyclev1alpha1.ChartValuesFrom{
							SecretRef: &lifecyclev1alpha1.SecretValueSource{
								Name: "missing-secret",
								Keys: []string{"values.yaml"},
							},
						},
					},
				},
			}

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("chart \"test-chart\" references a \"missing-secret\" secret that is missing from the \"kube-system\" namespace")))
		})

		It("Should be denied if ComponentConfig references a missing secret key", func() {
			release.Spec.Version = updateReleaseVersion
			release.Spec.ComponentConfig = &lifecyclev1alpha1.ComponentConfig{
				Helm: []lifecyclev1alpha1.ChartConfig{
					{
						Chart: testChartName,
						ValuesFrom: lifecyclev1alpha1.ChartValuesFrom{
							SecretRef: &lifecyclev1alpha1.SecretValueSource{
								Name: existingSecretName,
								Keys: []string{"valeus.yaml"},
							},
						},
					},
				},
			}

			err := k8sClient.Update(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("chart \"test-chart\" references a \"valeus.yaml\" key that is missing from the \"existing-secret\" secret")))
		})

		It("Should pass if the new release version is higher than the last applied one", func() {
			release.Spec.Version = updateReleaseVersion
			Expect(k8sClient.Update(ctx, release)).To(Succeed())
		})

		It("Should pass when configuring a helm chart's values from an existing secret", func() {
			release.Spec.Version = "1.0.2"
			release.Spec.ComponentConfig = &lifecyclev1alpha1.ComponentConfig{
				Helm: []lifecyclev1alpha1.ChartConfig{
					{
						Chart: testChartName,
						ValuesFrom: lifecyclev1alpha1.ChartValuesFrom{
							SecretRef: &lifecyclev1alpha1.SecretValueSource{
								Name: existingSecretName,
								Keys: []string{"values.yaml"},
							},
						},
					},
				},
			}

			Expect(k8sClient.Update(ctx, release)).To(Succeed())
		})
	})

	Context("When updating a Release at the version that is applied", Ordered, func() {
		var release *lifecyclev1alpha1.Release

		setApplied := func(status metav1.ConditionStatus, reason string) {
			GinkgoHelper()

			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: testReleaseName, Namespace: testNamespace}, release)).To(Succeed())
			release.Status.Version = release.Spec.Version
			meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{Type: lifecyclev1alpha1.ConditionApplied, Status: status, Reason: reason})
			Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())
		}

		// patch sends a merge patch of the spec, as a user does. The typed client would also send an empty
		// "valuesFrom", which the schema of the Release does not accept without a secret reference.
		patch := func(spec string) error {
			target := &lifecyclev1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: testReleaseName, Namespace: testNamespace}}
			return k8sClient.Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(`{"spec":`+spec+`}`)))
		}

		chartValues := func(values string) string {
			return `{"componentConfiguration":{"helm":[{"chart":"` + testChartName + `","values":` + values + `}]}}`
		}

		BeforeEach(func() {
			release = &lifecyclev1alpha1.Release{}
			setApplied(metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded)
		})

		It("Should pass when only the values of a chart change", func() {
			Expect(patch(chartValues(`{"replicaCount":2}`))).To(Succeed())
		})

		It("Should pass when the same values are sent again", func() {
			Expect(patch(chartValues(`{"replicaCount":2}`))).To(Succeed())
		})

		It("Should be denied when the values come from a secret that is missing", func() {
			err := patch(`{"componentConfiguration":{"helm":[{"chart":"` + testChartName + `","valuesFrom":{"secretRef":{"name":"missing-secret","keys":["values.yaml"]}}}]}}`)
			Expect(err).To(MatchError(ContainSubstring("references a \"missing-secret\" secret that is missing")))
		})

		It("Should be denied when anything but the component configuration changes", func() {
			err := patch(fmt.Sprintf(`{"disableDrain":%t}`, !release.Spec.DisableDrain))
			Expect(err).To(MatchError(ContainSubstring("any edits over \"release\" other than to the component configuration must come with an increment of the version")))
		})

		It("Should be denied when the registry changes together with the values", func() {
			err := patch(`{"registry":"other.example.com/release","componentConfiguration":{"helm":[{"chart":"` + testChartName + `","values":{"replicaCount":3}}]}}`)
			Expect(err).To(MatchError(ContainSubstring("other than to the component configuration must come with an increment of the version")))
		})

		It("Should be denied while a change of the values is being applied", func() {
			setApplied(metav1.ConditionFalse, lifecyclev1alpha1.UpgradeInProgress)

			err := patch(chartValues(`{"replicaCount":3}`))
			Expect(err).To(MatchError(ContainSubstring("cannot edit while upgrade is in \"InProgress\" state")))
		})

		It("Should pass when the values are corrected after a change of the values has failed", func() {
			setApplied(metav1.ConditionFalse, lifecyclev1alpha1.UpgradeFailed)

			Expect(patch(chartValues(`{"replicaCount":3}`))).To(Succeed())
		})

		It("Should pass when a later version is set after a change of the values has failed", func() {
			setApplied(metav1.ConditionFalse, lifecyclev1alpha1.UpgradeFailed)

			Expect(patch(`{"version":"1.0.3"}`)).To(Succeed())
		})

		It("Should pass when the component configuration is removed", func() {
			Expect(patch(`{"componentConfiguration":null}`)).To(Succeed())
		})
	})

	Context("When deleting Release under Validating Webhook", Ordered, func() {
		release := &lifecyclev1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testReleaseName,
				Namespace: testNamespace,
			},
			Spec: lifecyclev1alpha1.ReleaseSpec{
				Registry: testRegistry,
				Version:  "1.0.0",
			},
		}

		It("Should be denied", func() {
			err := k8sClient.Delete(ctx, release)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("deleting release objects is not allowed")))
		})
	})

})
