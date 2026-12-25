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
	"strings"
	"testing"
	"time"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	c58ControlPlane = "e3p-cp1"
	c58Upgrade      = "upgrade"
)

const c58FallbackMessage = plan.TrialFallbackPrefix + " node w1 fell back from the trial boot of OS image reg/os:2 (snapshot 3) to snapshot 2 in phase OS: " +
	"the health check did not pass within 900 s: exit status 1. The node runs its previous operating system and is not upgraded again; the upgrade stops here."

// C58: the worker's new snapshot was booted on trial and did not become healthy; the boot assessment rebooted it into
// the snapshot it ran before. The job's next pods find it fallen back and end with the fallback's exit code.
func c58FallbackPods(planName string, at time.Time) []client.Object {
	return []client.Object{
		// The pod that upgraded the node and asked for the reboot into the trial.
		withCreated(attemptPod("apply-trial", "w1", planName, corev1.PodFailed, nil,
			[]corev1.ContainerStatus{ended(c58Upgrade, 255, "Unknown", "", at)}), at.Add(-5*time.Minute)),
		// Two pods on the fallback (the job starts a new one after its back-off).
		withCreated(attemptPod("apply-fell1", "w1", planName, corev1.PodFailed, nil,
			[]corev1.ContainerStatus{ended(c58Upgrade, plan.TrialFallbackExitCode, "Error", c58FallbackMessage, at.Add(16*time.Minute))}), at.Add(15*time.Minute)),
		withCreated(attemptPod("apply-fell2", "w1", planName, corev1.PodFailed, nil,
			[]corev1.ContainerStatus{ended(c58Upgrade, plan.TrialFallbackExitCode, "Error", c58FallbackMessage, at.Add(17*time.Minute))}), at.Add(16*time.Minute)),
	}
}

func TestANodeThatFellBackFromItsTrialBootStopsThePhase(t *testing.T) {
	ctx := context.Background()
	const planName = "elemental-os-worker-16-1-79-91-e3p-3"
	at := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)

	desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: planName, Namespace: agentNamespace}}
	existing := desired.DeepCopy()
	existing.Status.Applying = []string{"w1"}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Spec: corev1.NodeSpec{Unschedulable: true}}

	objects := append([]client.Object{existing, node}, c58FallbackPods(planName, at)...)
	fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), objects...)

	log := &reconcilers.AttemptLog{}
	rec := reconcilers.NewSUCPlanReconciler(fakeClient)
	rec.Attempts, rec.Now = log, func() time.Time { return at.Add(18 * time.Minute) }

	result, err := rec.Reconcile(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("a node that fell back fails the phase while the job still runs: %+v", result.Status)
	}
	for _, want := range []string{
		"Plan " + planName + ": node w1 fell back from the trial boot of the new operating system to the snapshot it ran before",
		"in phase OS: the health check did not pass within 900 s",
		"The upgrade stops here and is not retried",
		"Still cordoned: w1",
	} {
		if !strings.Contains(result.Status.Message, want) {
			t.Errorf("the status must say %q, got %q", want, result.Status.Message)
		}
	}

	// The fallback attempts are reported at once (exit code 3 is the step's own verdict, not an interruption); the
	// reboot into the trial is held back, as a planned reboot is.
	got := log.Drain()
	pods := map[string]lifecyclev1alpha1.FailedAttempt{}
	for _, a := range got {
		pods[a.Pod] = a
	}
	if len(got) != 2 || pods["apply-fell1"].ExitCode == nil || *pods["apply-fell1"].ExitCode != plan.TrialFallbackExitCode ||
		!strings.HasPrefix(pods["apply-fell2"].Message, plan.TrialFallbackPrefix) {
		t.Errorf("the two fallback attempts, not the reboot into the trial: %+v", got)
	}

	after := &upgradecattlev1.Plan{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(desired), after); err != nil {
		t.Fatal(err)
	}
	if _, retried := after.Annotations[reconcilers.PlanRetriesAnnotation]; retried {
		t.Errorf("a plan with a node that fell back is not retried: %v", after.Annotations)
	}
}

// When the job has given up (its back-off limit), the failed plan is still not retried: the node would fall back again.
func TestAFailedPlanWithAFallbackIsNotRetried(t *testing.T) {
	ctx := context.Background()
	const planName = "elemental-os-worker-16-1-79-91-e3p-3"
	at := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)

	desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: planName, Namespace: agentNamespace}}
	existing := desired.DeepCopy()
	existing.Status.Applying = []string{"w1"}
	existing.Status.Conditions = []genericcondition.GenericCondition{{
		Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: reconcilers.PlanReasonJobFailed, Message: "Job has reached the specified backoff limit",
	}}

	objects := append([]client.Object{existing, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}}}, c58FallbackPods(planName, at)...)
	fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), objects...)
	rec := reconcilers.NewSUCPlanReconciler(fakeClient)
	rec.Attempts, rec.Now = &reconcilers.AttemptLog{}, func() time.Time { return at.Add(time.Hour) }

	result, err := rec.Reconcile(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed || !strings.Contains(result.Status.Message, "node w1 fell back") ||
		strings.Contains(result.Status.Message, "Retry") {
		t.Errorf("failed with the fallback, no retry: %+v", result.Status)
	}
	after := &upgradecattlev1.Plan{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(desired), after); err != nil {
		t.Fatal(err)
	}
	if _, retried := after.Annotations[reconcilers.PlanRetriesAnnotation]; retried {
		t.Errorf("not retried: %v", after.Annotations)
	}

	// Without a fallback the same failed plan is retried, as before.
	plain := existing.DeepCopy()
	plain.ResourceVersion = ""
	plainClient := testutil.NewFakeClient(testutil.NewTestScheme(), plain, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}},
		attemptPod("apply-err", "w1", planName, corev1.PodFailed, nil, []corev1.ContainerStatus{ended(c58Upgrade, 1, "Error", "ERROR: the OS upgrade failed.", at)}))
	rec = reconcilers.NewSUCPlanReconciler(plainClient)
	rec.Attempts, rec.Now = &reconcilers.AttemptLog{}, func() time.Time { return at.Add(time.Hour) }
	if result, err = rec.Reconcile(ctx, desired); err != nil || !strings.Contains(result.Status.Message, "Retry 1 of 3") {
		t.Errorf("an ordinary failure is retried: %+v %v", result, err)
	}
}

// The OS plans pass the release manifest (for the release marker of the new snapshot) and the trial settings of the
// Lifecycle Manager to their upgrade step; without the trial they carry no trial setting.
func TestTheOSPlansCarryTheReleaseManifestAndTheTrialSettings(t *testing.T) {
	ctx := context.Background()
	ready := []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	cp := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: c58ControlPlane, Labels: map[string]string{plan.ControlPlaneLabel: labelTrue}},
		Status: corev1.NodeStatus{Conditions: ready, NodeInfo: corev1.NodeSystemInfo{KubeletVersion: c54Kubelet}}}
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Status: corev1.NodeStatus{Conditions: ready, NodeInfo: corev1.NodeSystemInfo{KubeletVersion: c54Kubelet}}}

	for _, trial := range []bool{true, false} {
		c := testutil.NewFakeClient(testutil.NewTestScheme(), cp.DeepCopy(), worker.DeepCopy())
		config := testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:16.1", "16.1"))
		config.ReleaseManifest = plan.ReleaseManifestURI("registry.example.com/e3p/rke2-manifest", "1.37.2-42.1-e3p.8")
		config.OSTrial, config.OSTrialTimeout = trial, 600

		var seen []*upgradecattlev1.Plan
		recorder := &testutil.MockPlanReconciler{ReconcileFn: func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			seen = append(seen, desired)
			return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.PlanComplete}}, nil
		}}
		if _, err := reconcilers.NewOSReconciler(c, recorder).Reconcile(ctx, config); err != nil {
			t.Fatal(err)
		}

		upgrades := 0
		for _, p := range seen {
			if !plan.IsOS(p.Name) || plan.IsOSPrePull(p.Name) {
				continue
			}
			upgrades++
			env := map[string]string{}
			for _, e := range p.Spec.Upgrade.Env {
				env[e.Name] = e.Value
			}
			want := map[string]string{"ELEMENTAL_UPGRADE_RELEASE_MANIFEST": "oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8"}
			if trial {
				want["ELEMENTAL_OS_TRIAL"], want["ELEMENTAL_OS_TRIAL_TIMEOUT"], want["ELEMENTAL_OS_TRIAL_STABLE"] = labelTrue, "600", "60"
			}
			if len(env) != len(want) {
				t.Errorf("trial %v, plan %s: %v", trial, p.Name, env)
			}
			for k, v := range want {
				if env[k] != v {
					t.Errorf("trial %v, plan %s: %s=%q, want %q", trial, p.Name, k, env[k], v)
				}
			}
		}
		if upgrades != 2 {
			t.Errorf("trial %v: the control plane and the worker plan, got %d", trial, upgrades)
		}
	}
}

// On a plan with a trial boot the pod after the reboot waits for the confirm, longer than rebootOutcomeAfter: the reboot into
// the trial is not counted as a failed attempt while it waits, nor once it has succeeded.
func TestTheWaitForTheConfirmIsNotAFailedAttempt(t *testing.T) {
	ctx := context.Background()
	const planName = "elemental-os-worker-16-1-79-91-e3p-3"
	at := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)

	for _, trial := range []bool{true, false} {
		desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: planName, Namespace: agentNamespace},
			Spec: upgradecattlev1.PlanSpec{Upgrade: &upgradecattlev1.ContainerSpec{Image: "reg/os:2"}}}
		plan.OSUpgrade{Trial: trial}.Apply(desired)
		existing := desired.DeepCopy()
		existing.Status.Applying = []string{"w1"}
		c := testutil.NewFakeClient(testutil.NewTestScheme(), existing,
			withCreated(attemptPod("apply-trial", "w1", planName, corev1.PodFailed, nil,
				[]corev1.ContainerStatus{ended(c58Upgrade, 255, "Unknown", "", at)}), at.Add(-5*time.Minute)),
			withCreated(attemptPod("apply-wait", "w1", planName, corev1.PodRunning, nil,
				[]corev1.ContainerStatus{{Name: c58Upgrade, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at.Add(2 * time.Minute))}}}}),
				at.Add(2*time.Minute)))
		log := &reconcilers.AttemptLog{}
		rec := reconcilers.NewSUCPlanReconciler(c)
		rec.Attempts, rec.Now = log, func() time.Time { return at.Add(8 * time.Minute) }
		if _, err := rec.Reconcile(ctx, desired); err != nil {
			t.Fatal(err)
		}
		got := log.Drain()
		if trial && len(got) != 0 {
			t.Errorf("with a trial boot the wait for the confirm is not a failure: %+v", got)
		}
		if !trial && len(got) != 1 {
			t.Errorf("without a trial a step that runs this long does the upgrade again, as before: %+v", got)
		}
	}
}
