package reconcilers_test

import (
	"context"
	"strings"
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

func attemptPod(name, node, planName string, phase corev1.PodPhase, initStatuses, statuses []corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cattle-system", Labels: map[string]string{upgradeapi.LabelPlan: planName}},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: phase, InitContainerStatuses: initStatuses, ContainerStatuses: statuses},
	}
}

func ended(name string, exitCode int32, reason, message string, at time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: exitCode, Reason: reason, Message: message, FinishedAt: metav1.NewTime(at)}}}
}

// A job of a plan is tried again many times before the system upgrade controller calls it failed, so an attempt
// that ended without success was reported nowhere, and its pod and log are gone when the plan is removed at the end
// of the phase (RUN-D: a control plane node lost power during its OS upgrade, "no failure and no retry was
// reported"; a drain container ended with exit 1 after a reboot, "its log is gone"; findings 6 and the J-UPGRADE-06 gap).
func TestAttemptsThatEndedWithoutSuccessAreReportedWhileTheJobGoesOn(t *testing.T) {
	ctx := context.Background()
	const planName = "elemental-os-control-plane-16-1"
	at := time.Date(2026, 12, 9, 0, 24, 33, 0, time.UTC)
	now := at.Add(2 * time.Minute)

	desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: planName, Namespace: "cattle-system"}}
	existing := desired.DeepCopy()
	existing.Status.Applying = []string{"cp-4hppz", "cp-5cwzq"}

	fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), existing,
		// A drain that failed 16 seconds after the reboot of its node; the next pod of the same job succeeded.
		attemptPod("apply-4wbx54", "cp-4hppz", planName, corev1.PodFailed,
			[]corev1.ContainerStatus{ended("cordon", 0, "Completed", "", at.Add(-time.Second)), ended("drain", 1, "Error", "error: unable to drain node cp-4hppz due to error", at)}, nil),
		attemptPod("apply-9zzzzz", "cp-4hppz", planName, corev1.PodSucceeded,
			[]corev1.ContainerStatus{ended("drain", 0, "Completed", "", at.Add(27*time.Second))}, []corev1.ContainerStatus{ended("upgrade", 0, "Completed", "", at.Add(time.Minute))}),
		// A node that lost power: the kubelet does not know how the container ended.
		attemptPod("apply-aaaaaa", "cp-5cwzq", planName, corev1.PodFailed, nil,
			[]corev1.ContainerStatus{ended("upgrade", 137, "ContainerStatusUnknown", "The container could not be located when the pod was terminated", time.Time{})}),
		// A pod that failed as a whole.
		attemptPod("apply-bbbbbb", "cp-5cwzq", planName, corev1.PodFailed, nil, nil),
		// The pod of another plan is not this plan's.
		attemptPod("other", "worker1", "elemental-os-worker-16-1", corev1.PodFailed, nil, []corev1.ContainerStatus{ended("upgrade", 1, "Error", "", at)}),
	)

	log := &reconcilers.AttemptLog{}
	rec := reconcilers.NewSUCPlanReconciler(fakeClient)
	rec.Attempts, rec.Now = log, func() time.Time { return now }

	result, err := rec.Reconcile(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("an attempt that failed is not a failed plan: %+v", result.Status)
	}
	for _, want := range []string{
		"Plan " + planName + " is currently applying on: [cp-4hppz cp-5cwzq]",
		"Attempts that ended without success, after which the job started again by itself:",
		"cp-4hppz: 1, the last at 2026-12-09T00:24:33Z, container drain ended with exit code 1 (Error)",
		"cp-5cwzq: 2, the last at 2026-12-09T00:26:33Z",
	} {
		if !strings.Contains(result.Status.Message, want) {
			t.Errorf("the status of the plan must say %q, got %q", want, result.Status.Message)
		}
	}

	got := log.Drain()
	if len(got) != 3 {
		t.Fatalf("three attempts ended without success, got %d: %+v", len(got), got)
	}
	byPod := map[string]lifecyclev1alpha1.FailedAttempt{}
	for _, a := range got {
		byPod[a.Pod] = a
	}
	if a := byPod["apply-4wbx54"]; a.Node != "cp-4hppz" || a.Plan != planName || a.Container != "drain" || a.ExitCode == nil || *a.ExitCode != 1 ||
		a.Reason != "Error" || !strings.HasPrefix(a.Message, "error: unable to drain node") || !a.At.Time.Equal(at) {
		t.Errorf("the failed drain: %+v", a)
	}
	if a := byPod["apply-aaaaaa"]; a.Container != "upgrade" || *a.ExitCode != 137 || a.Reason != "ContainerStatusUnknown" || !a.At.Time.Equal(now) {
		t.Errorf("the container the kubelet lost: %+v", a)
	}
	if a := byPod["apply-bbbbbb"]; a.Container != "" || a.ExitCode != nil || a.Node != "cp-5cwzq" {
		t.Errorf("the pod that failed as a whole: %+v", a)
	}
	if len(log.Drain()) != 0 {
		t.Error("the log is empty after it was read")
	}

	// Without a log nothing is looked for and the text is as before.
	plain := reconcilers.NewSUCPlanReconciler(fakeClient)
	if result, err = plain.Reconcile(ctx, desired); err != nil || result.Status.Message != "Plan "+planName+" is currently applying on: [cp-4hppz cp-5cwzq]" {
		t.Errorf("without a log: %+v %v", result, err)
	}
}
