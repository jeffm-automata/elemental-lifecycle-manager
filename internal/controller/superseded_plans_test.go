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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
)

// A Release that is changed while it is applied leaves the plans of the version before behind. With one pass per node
// a second control plane plan beside one that is at work could take two control plane nodes out at the same time,
// and deleting a plan that is at work leaves its node cordoned.
var _ = Describe("Plans of another version of the Release, with one pass per node", func() {
	const (
		releaseName   = "platform"
		versionBefore = "1.0.0"
		versionNow    = "1.1.0"
	)

	var (
		ctx        context.Context
		fakeClient client.Client
		reconciler *ReleaseReconciler
		pipelined  int
	)

	// newPlan returns a plan of the Release as the reconcilers label it.
	newPlan := func(name, version string, applying []string, complete *genericcondition.GenericCondition) *upgradecattlev1.Plan {
		p := &upgradecattlev1.Plan{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: plan.Namespace,
				Labels: map[string]string{
					lifecyclev1alpha1.ReleaseNameLabel:    releaseName,
					lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(version),
				},
			},
			Status: upgradecattlev1.PlanStatus{Applying: applying},
		}
		if complete != nil {
			p.Status.Conditions = []genericcondition.GenericCondition{*complete}
		}
		return p
	}

	newJob := func(name, planName string, conditions ...batchv1.JobCondition) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: plan.Namespace, Labels: map[string]string{upgradeapi.LabelPlan: planName}},
			Status:     batchv1.JobStatus{Conditions: conditions},
		}
	}

	exists := func(name string) bool {
		err := fakeClient.Get(ctx, types.NamespacedName{Namespace: plan.Namespace, Name: name}, &upgradecattlev1.Plan{})
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			return false
		}
		return true
	}

	completeTrue := &genericcondition.GenericCondition{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionTrue}
	jobFailed := &genericcondition.GenericCondition{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: "JobFailed"}
	syncJob := &genericcondition.GenericCondition{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: "SyncJob"}

	BeforeEach(func() {
		ctx = context.Background()
		pipelined = 0

		release := &lifecyclev1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: releaseName},
			Spec:       lifecyclev1alpha1.ReleaseSpec{Version: versionNow, Registry: "registry.example.com/release", DisableDrain: true},
		}
		// The process took over and the conditions are those of this generation: the pipeline is next.
		setCondition(release, upgrade.PhaseLCM.ConditionType(), metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "LCM charts upgraded")
		initializePendingConditions(release, []upgrade.Phase{upgrade.PhaseOS})

		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme(), release)

		reconciler = &ReleaseReconciler{
			Client: fakeClient,
			Scheme: fakeClient.Scheme(),
			RetrieveManifest: func(context.Context, string, string) (*resolver.ResolvedManifest, error) {
				return &resolver.ResolvedManifest{
					CorePlatform: &core.ReleaseManifest{
						Components: core.Components{
							OperatingSystem: &core.OperatingSystem{Image: core.Image{Base: "registry.example.com/os:1.1.0"}},
							Kubernetes:      &core.Kubernetes{Version: "v1.37.2+rke2r1", Image: "registry.example.com/k8s"},
						},
					},
				}, nil
			},
			Pipeline:       upgrade.NewPipeline(countingPhaseHandler{phase: upgrade.PhaseOS, calls: &pipelined}),
			HelmClient:     testutil.NewMockHelmClient(),
			OnePassUpgrade: true,
		}
	})

	reconcileRelease := func() (*lifecyclev1alpha1.Release, reconcile.Result) {
		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: releaseName}})
		Expect(err).NotTo(HaveOccurred())

		release := &lifecyclev1alpha1.Release{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Name: releaseName}, release)).To(Succeed())
		return release, result
	}

	It("starts nothing of the new version while a plan of the version before is at work on a node, and does not delete that plan", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-0-0", versionBefore, []string{"cp2"}, syncJob))).To(Succeed())
		Expect(fakeClient.Create(ctx, newJob("apply-elemental-os-control-plane-1-0-0-on-cp2", "elemental-os-control-plane-1-0-0"))).To(Succeed())

		release, result := reconcileRelease()

		Expect(pipelined).To(BeZero())
		Expect(result.RequeueAfter).To(Equal(requeueInterval))
		Expect(exists("elemental-os-control-plane-1-0-0")).To(BeTrue())

		applied := apimeta.FindStatusCondition(release.Status.Conditions, lifecyclev1alpha1.ConditionApplied)
		Expect(applied).NotTo(BeNil())
		Expect(applied.Status).To(Equal(metav1.ConditionFalse))
		Expect(applied.Reason).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
		Expect(applied.Message).To(Equal("Waiting for plans of another version to finish on their nodes: elemental-os-control-plane-1-0-0 on cp2"))
	})

	It("deletes the plan of the version before and goes on once that plan is no longer at work", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-0-0", versionBefore, nil, completeTrue))).To(Succeed())
		Expect(fakeClient.Create(ctx, newJob("apply-elemental-os-control-plane-1-0-0-on-cp2", "elemental-os-control-plane-1-0-0",
			batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}))).To(Succeed())

		reconcileRelease()

		Expect(exists("elemental-os-control-plane-1-0-0")).To(BeFalse())
		Expect(pipelined).To(Equal(1))
	})

	It("deletes a plan of the version before that has not started and one that has failed with no job left running", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-worker-1-0-0", versionBefore, nil, nil))).To(Succeed())
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-0-0", versionBefore, []string{"cp2"}, jobFailed))).To(Succeed())
		Expect(fakeClient.Create(ctx, newJob("apply-elemental-os-control-plane-1-0-0-on-cp2", "elemental-os-control-plane-1-0-0",
			batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}))).To(Succeed())

		reconcileRelease()

		// The new version is the way forward for the node of the failed job: its plan runs a job on that node.
		Expect(exists("elemental-os-worker-1-0-0")).To(BeFalse())
		Expect(exists("elemental-os-control-plane-1-0-0")).To(BeFalse())
		Expect(pipelined).To(Equal(1))
	})

	It("waits for a failed plan that still has a job running on another node", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-worker-1-0-0", versionBefore, []string{"worker1", "worker2"}, jobFailed))).To(Succeed())
		Expect(fakeClient.Create(ctx, newJob("apply-elemental-os-worker-1-0-0-on-worker1", "elemental-os-worker-1-0-0",
			batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}))).To(Succeed())
		Expect(fakeClient.Create(ctx, newJob("apply-elemental-os-worker-1-0-0-on-worker2", "elemental-os-worker-1-0-0"))).To(Succeed())

		reconcileRelease()

		Expect(exists("elemental-os-worker-1-0-0")).To(BeTrue())
		Expect(pipelined).To(BeZero())
	})

	It("waits for a plan that SUC has given a node but no job yet", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-0-0", versionBefore, []string{"cp3"}, syncJob))).To(Succeed())

		reconcileRelease()

		Expect(exists("elemental-os-control-plane-1-0-0")).To(BeTrue())
		Expect(pipelined).To(BeZero())
	})

	It("deletes the idle plans of the version before at once and keeps waiting for the one at work", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-0-0", versionBefore, []string{"cp2"}, syncJob))).To(Succeed())
		Expect(fakeClient.Create(ctx, newJob("apply-elemental-os-control-plane-1-0-0-on-cp2", "elemental-os-control-plane-1-0-0"))).To(Succeed())
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-prepull-1-0-0", versionBefore, nil, completeTrue))).To(Succeed())

		reconcileRelease()

		Expect(exists("elemental-os-prepull-1-0-0")).To(BeFalse())
		Expect(exists("elemental-os-control-plane-1-0-0")).To(BeTrue())
		Expect(pipelined).To(BeZero())
	})

	It("leaves the plans of the version that is applied, and the plans of other Releases, alone", func() {
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-1-0", versionNow, []string{"cp1"}, syncJob))).To(Succeed())
		other := newPlan("someone-elses-plan", versionBefore, []string{"cp2"}, syncJob)
		other.Labels[lifecyclev1alpha1.ReleaseNameLabel] = "another-release"
		Expect(fakeClient.Create(ctx, other)).To(Succeed())

		reconcileRelease()

		Expect(exists("elemental-os-control-plane-1-1-0")).To(BeTrue())
		Expect(exists("someone-elses-plan")).To(BeTrue())
		Expect(pipelined).To(Equal(1))
	})

	It("does none of this without the option", func() {
		reconciler.OnePassUpgrade = false
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-control-plane-1-0-0", versionBefore, []string{"cp2"}, syncJob))).To(Succeed())
		Expect(fakeClient.Create(ctx, newPlan("elemental-os-prepull-1-0-0", versionBefore, nil, completeTrue))).To(Succeed())

		reconcileRelease()

		Expect(exists("elemental-os-control-plane-1-0-0")).To(BeTrue())
		Expect(exists("elemental-os-prepull-1-0-0")).To(BeTrue())
		Expect(pipelined).To(Equal(1))
	})
})

// countingPhaseHandler is a phase that is in progress and counts how often the pipeline ran it.
type countingPhaseHandler struct {
	phase upgrade.Phase
	calls *int
}

func (c countingPhaseHandler) Phase() upgrade.Phase {
	return c.phase
}

func (c countingPhaseHandler) Reconcile(context.Context, *upgrade.Config) (*upgrade.PhaseStatus, error) {
	*c.calls++
	return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: "OS upgrade in progress"}, nil
}
