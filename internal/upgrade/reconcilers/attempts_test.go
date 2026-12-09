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
	"sigs.k8s.io/controller-runtime/pkg/client"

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
		// The pod after them is doing the upgrade again: the node came back on the system it ran before, so the two
		// before it were attempts that failed and not the reboot of the upgrade (see the test below).
		attemptPod("apply-cccccc", "cp-5cwzq", planName, corev1.PodRunning, nil,
			[]corev1.ContainerStatus{{Name: "upgrade", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at)}}}}),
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

func withCreated(pod *corev1.Pod, at time.Time) *corev1.Pod {
	pod.CreationTimestamp = metav1.NewTime(at)
	return pod
}

func running(name string, since time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(since)}}}
}

// The upgrade step ends by rebooting its node, and the kubelet reports the container it lost to that reboot exactly
// as one lost to a power cut. First lab run with status.failedAttempts (L4b): six entries after an upgrade with one
// power cut (the cut and five reboots; exit 255 "Unknown" four times, 143 "Error" once), five after a healthy one.
func TestTheRebootOfAnUpgradeIsNotAnAttemptThatFailed(t *testing.T) {
	ctx := context.Background()
	const planName = "elemental-os-control-plane-16-1"
	t0 := time.Date(2026, 12, 9, 4, 30, 0, 0, time.UTC)
	min := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	lost := func() []corev1.ContainerStatus {
		return []corev1.ContainerStatus{ended("upgrade", 255, "Unknown", "", time.Time{})}
	}
	done := func(m int) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{ended("upgrade", 0, "Completed", "", min(m))}
	}

	attemptsOf := func(now time.Time, pods ...*corev1.Pod) map[string]lifecyclev1alpha1.FailedAttempt {
		t.Helper()
		desired := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: planName, Namespace: "cattle-system"}}
		existing := desired.DeepCopy()
		existing.Status.Applying = []string{"cp1"}
		objects := []client.Object{existing}
		for _, pod := range pods {
			objects = append(objects, pod)
		}
		log := &reconcilers.AttemptLog{}
		rec := reconcilers.NewSUCPlanReconciler(testutil.NewFakeClient(testutil.NewTestScheme(), objects...))
		rec.Attempts, rec.Now = log, func() time.Time { return now }
		if _, err := rec.Reconcile(ctx, desired); err != nil {
			t.Fatal(err)
		}
		out := map[string]lifecyclev1alpha1.FailedAttempt{}
		for _, a := range log.Drain() {
			out[a.Pod+"/"+a.Container] = a
		}
		return out
	}

	// A healthy node: its pod is lost to the reboot, the next pod finds the node on the new system.
	healthy := []*corev1.Pod{
		withCreated(attemptPod("a1", "cp1", planName, corev1.PodFailed, nil, lost()), min(0)),
		withCreated(attemptPod("a2", "cp1", planName, corev1.PodSucceeded, nil, done(12)), min(11)),
		// The shutdown reached this container before the kubelet lost it: 143, "Error". Still the reboot.
		withCreated(attemptPod("b1", "cp2", planName, corev1.PodFailed, nil, []corev1.ContainerStatus{ended("upgrade", 143, "Error", "", min(20))}), min(13)),
		withCreated(attemptPod("b2", "cp2", planName, corev1.PodSucceeded, nil, done(23)), min(22)),
	}
	if got := attemptsOf(min(30), healthy...); len(got) != 0 {
		t.Errorf("a healthy upgrade has no attempt that failed, got %+v", got)
	}

	// A power cut: the node comes back on the system it ran before, the upgrade is done again and ends with the
	// reboot. One attempt failed: the first.
	cut := []*corev1.Pod{
		withCreated(attemptPod("c1", "cp1", planName, corev1.PodFailed, nil, lost()), min(0)),
		withCreated(attemptPod("c2", "cp1", planName, corev1.PodFailed, nil, lost()), min(4)),
		withCreated(attemptPod("c3", "cp1", planName, corev1.PodSucceeded, nil, done(16)), min(15)),
	}
	got := attemptsOf(min(30), cut...)
	if a, ok := got["c1/upgrade"]; len(got) != 1 || !ok || a.Node != "cp1" || *a.ExitCode != 255 || a.Reason != "Unknown" {
		t.Errorf("exactly the power cut is listed, got %+v", got)
	}

	// While it happens. Right after an interruption nothing is known ...
	if got = attemptsOf(min(3), cut[0]); len(got) != 0 {
		t.Errorf("an interruption with nothing after it is not listed yet, got %+v", got)
	}
	// ... nor while the next pod drains, or while its upgrade step has only just started ...
	next := withCreated(attemptPod("c2", "cp1", planName, corev1.PodRunning, []corev1.ContainerStatus{ended("drain", 0, "Completed", "", min(5))},
		[]corev1.ContainerStatus{running("upgrade", min(5))}), min(4))
	if got = attemptsOf(min(5).Add(30*time.Second), cut[0], next); len(got) != 0 {
		t.Errorf("an upgrade step that has just started does not tell yet, got %+v", got)
	}
	// ... but a step that is still running after a minute and a half is doing the upgrade again: the cut is named
	// while the node is still being worked on, not at the end.
	if got = attemptsOf(min(7), cut[0], next); len(got) != 1 || got["c1/upgrade"].Pod != "c1" {
		t.Errorf("the upgrade is being done again: the interruption was a failure, got %+v", got)
	}

	// A drain that failed on the node that had just come back from its reboot (RUN-D) is listed; the reboot before
	// it is still the reboot, because the pod after the failed drain found the node on the new system.
	afterReboot := []*corev1.Pod{
		withCreated(attemptPod("d1", "cp1", planName, corev1.PodFailed, nil, lost()), min(0)),
		withCreated(attemptPod("d2", "cp1", planName, corev1.PodFailed, []corev1.ContainerStatus{ended("drain", 1, "Error", "", min(11))}, nil), min(10)),
		withCreated(attemptPod("d3", "cp1", planName, corev1.PodSucceeded, nil, done(13)), min(12)),
	}
	got = attemptsOf(min(30), afterReboot...)
	if _, ok := got["d2/drain"]; len(got) != 1 || !ok {
		t.Errorf("the failed drain and nothing else, got %+v", got)
	}

	// A step that ends by itself with an error says why and is listed at once, whatever follows.
	failed := withCreated(attemptPod("e1", "cp1", planName, corev1.PodFailed, nil,
		[]corev1.ContainerStatus{ended("upgrade", 1, "Error", "ERROR: the OS upgrade failed. The Kubernetes binary of the node is not touched and the node is not rebooted.", min(3))}), min(0))
	got = attemptsOf(min(4), failed)
	if a, ok := got["e1/upgrade"]; len(got) != 1 || !ok || !strings.HasPrefix(a.Message, "ERROR: the OS upgrade failed") {
		t.Errorf("a step that failed by itself, got %+v", got)
	}

	// A pod that failed as a whole (its node went away) follows the same rule as a lost container.
	whole := []*corev1.Pod{
		withCreated(attemptPod("f1", "cp1", planName, corev1.PodFailed, nil, nil), min(0)),
		withCreated(attemptPod("f2", "cp1", planName, corev1.PodSucceeded, nil, done(12)), min(11)),
	}
	if got = attemptsOf(min(30), whole...); len(got) != 0 {
		t.Errorf("a pod lost to the reboot, got %+v", got)
	}
	if got = attemptsOf(min(30), whole[0], withCreated(attemptPod("f2", "cp1", planName, corev1.PodFailed, nil, lost()), min(4))); len(got) != 1 || got["f1/"].Pod != "f1" {
		t.Errorf("a pod lost to a power cut, got %+v", got)
	}
}
