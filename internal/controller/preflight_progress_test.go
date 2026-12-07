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
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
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
)

var allPhases = []upgrade.Phase{upgrade.PhasePriorityHelmCharts, upgrade.PhaseOS, upgrade.PhaseKubernetes, upgrade.PhaseHelmCharts}

const (
	progressK8s    = "v1.37.2+rke2r1"
	progressOldK8s = "v1.37.1+rke2r1"
	cpPlanName     = "elemental-os-control-plane-16-1"
	wkPlanName     = "elemental-os-worker-16-1"
	planHash       = "abc123"
)

// progressNode is a node of a cluster that is being upgraded: osDone says whether the OS plan of its kind has
// finished on it, kubelet is the Kubernetes version that it reports.
func progressNode(name string, controlPlane, osDone bool, kubelet string) corev1.Node {
	labels := map[string]string{}
	planName := wkPlanName
	if controlPlane {
		labels[plan.ControlPlaneLabel] = "true"
		planName = cpPlanName
	}
	if osDone {
		labels[upgradeapi.LabelPlanName(planName)] = planHash
	}
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubelet}}}
}

func progressConditions(trueTypes ...string) []metav1.Condition {
	rel := &lifecyclev1alpha1.Release{}
	initializePendingConditions(rel, allPhases)
	for _, conditionType := range trueTypes {
		setCondition(rel, conditionType, metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "done")
	}
	return rel.Status.Conditions
}

func progressOf(conditions []metav1.Condition, previous *lifecyclev1alpha1.ReleaseProgress, nodes ...corev1.Node) *lifecyclev1alpha1.ReleaseProgress {
	plans := map[string]*upgradecattlev1.Plan{
		cpPlanName: {ObjectMeta: metav1.ObjectMeta{Name: cpPlanName}, Status: upgradecattlev1.PlanStatus{LatestHash: planHash}},
		wkPlanName: {ObjectMeta: metav1.ObjectMeta{Name: wkPlanName}, Status: upgradecattlev1.PlanStatus{LatestHash: planHash}},
	}
	return computeProgress(progressInput{
		Conditions: conditions, Phases: allPhases, Nodes: nodes, KubernetesVersion: progressK8s,
		OSPlans: plans, OSControlPlanePlan: cpPlanName, OSWorkerPlan: wkPlanName, Previous: previous,
	})
}

// A 3 + 2 cluster has 3 steps for the phases without nodes and 10 for its nodes: 13 in all.
func TestProgressOfAnUpgrade(t *testing.T) {
	lcm, priority := upgrade.PhaseLCM.ConditionType(), upgrade.PhasePriorityHelmCharts.ConditionType()
	osPhase, k8sPhase := upgrade.PhaseOS.ConditionType(), upgrade.PhaseKubernetes.ConditionType()

	nodes := func(osDone, k8sDone int) []corev1.Node {
		names := []string{"cp1", "cp2", "cp3", "worker1", "worker2"}
		out := make([]corev1.Node, 0, len(names))
		for i, name := range names {
			kubelet := progressOldK8s
			if i < k8sDone {
				kubelet = progressK8s
			}
			out = append(out, progressNode(name, i < 3, i < osDone, kubelet))
		}
		return out
	}

	steps := []struct {
		name       string
		conditions []metav1.Condition
		osDone     int
		k8sDone    int
		percent    int32
		upgraded   int32
		phase      string
	}{
		{"nothing started", progressConditions(), 0, 0, 0, 0, "LCM"},
		{"Lifecycle Manager upgraded", progressConditions(lcm), 0, 0, 7, 0, "ManifestResolved"},
		{"priority charts upgraded", progressConditions(lcm, lifecyclev1alpha1.ConditionManifestResolved, priority), 0, 0, 15, 0, "OS"},
		{"first control plane node in one pass", progressConditions(lcm, lifecyclev1alpha1.ConditionManifestResolved, priority), 1, 1, 30, 1, "OS"},
		{"OS of three nodes, Kubernetes of two", progressConditions(lcm, lifecyclev1alpha1.ConditionManifestResolved, priority), 3, 2, 53, 2, "OS"},
		{"OS phase done, Kubernetes of four nodes", progressConditions(lcm, lifecyclev1alpha1.ConditionManifestResolved, priority, osPhase), 5, 4, 84, 4, "Kubernetes"},
		{"nodes done, charts left", progressConditions(lcm, lifecyclev1alpha1.ConditionManifestResolved, priority, osPhase, k8sPhase), 5, 5, 92, 5, "HelmCharts"},
	}

	var previous *lifecyclev1alpha1.ReleaseProgress
	for _, step := range steps {
		got := progressOf(step.conditions, previous, nodes(step.osDone, step.k8sDone)...)

		if got.Percent != step.percent || got.NodesUpgraded != step.upgraded || got.NodesTotal != 5 || got.Phase != step.phase {
			t.Errorf("%s: got %d%%, %d of %d nodes, phase %s; want %d%%, %d of 5 nodes, phase %s",
				step.name, got.Percent, got.NodesUpgraded, got.NodesTotal, got.Phase, step.percent, step.upgraded, step.phase)
		}
		if previous != nil && (got.Percent < previous.Percent || got.NodesUpgraded < previous.NodesUpgraded) {
			t.Errorf("%s: the progress went back", step.name)
		}
		previous = got
	}

	if want := "5 of 5 nodes upgraded (92%), phase HelmCharts"; previous.Summary != want {
		t.Errorf("summary %q, want %q", previous.Summary, want)
	}
}

func TestProgressIsCompleteOnlyWhenApplied(t *testing.T) {
	everything := progressConditions(upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved,
		upgrade.PhasePriorityHelmCharts.ConditionType(), upgrade.PhaseOS.ConditionType(),
		upgrade.PhaseKubernetes.ConditionType(), upgrade.PhaseHelmCharts.ConditionType())
	node := progressNode("cp1", true, true, progressK8s)

	// Every step is done, and the controller has not recorded the version as applied yet.
	if got := progressOf(everything, nil, node); got.Percent != 99 || got.Phase != progressPhaseDone {
		t.Errorf("before the release is applied: %d%%, phase %s; want 99%%", got.Percent, got.Phase)
	}

	got := computeProgress(progressInput{Conditions: everything, Phases: allPhases, Nodes: []corev1.Node{node}, Applied: true,
		Applying: []string{"cp1"}, Previous: &lifecyclev1alpha1.ReleaseProgress{Percent: 99, NodesUpgraded: 1}})
	if got.Percent != 100 || got.Phase != progressPhaseDone || got.NodesUpgraded != 1 || len(got.CurrentNodes) != 0 {
		t.Errorf("applied: %+v", got)
	}
}

func TestProgressDoesNotGoBack(t *testing.T) {
	conditions := progressConditions(upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved, upgrade.PhasePriorityHelmCharts.ConditionType())
	done, notDone := progressNode("cp1", true, true, progressK8s), progressNode("worker1", false, false, progressOldK8s)

	before := progressOf(conditions, nil, done, notDone)
	if before.Percent != 57 || before.NodesUpgraded != 1 {
		t.Fatalf("unexpected start: %+v", before)
	}

	// A node joins during the upgrade: more steps, the same number done.
	joined := progressOf(conditions, before, done, notDone, progressNode("worker2", false, false, progressOldK8s))
	if joined.Percent != 57 || joined.NodesUpgraded != 1 || joined.NodesTotal != 3 {
		t.Errorf("after a node joined: %+v", joined)
	}

	// The plan is recreated for a retry and its hash on the nodes no longer matches for a moment.
	in := progressInput{Conditions: conditions, Phases: allPhases, Nodes: []corev1.Node{done, notDone}, KubernetesVersion: progressK8s,
		OSPlans:            map[string]*upgradecattlev1.Plan{cpPlanName: {Status: upgradecattlev1.PlanStatus{LatestHash: "other"}}},
		OSControlPlanePlan: cpPlanName, OSWorkerPlan: wkPlanName, Previous: before}
	if got := computeProgress(in); got.Percent != 57 || got.NodesUpgraded != 1 {
		t.Errorf("after the plan changed: %+v", got)
	}

	// A new generation of the Release starts again: the controller passes no previous progress then.
	if got := progressOf(progressConditions(), nil, notDone); got.Percent != 0 || got.NodesUpgraded != 0 {
		t.Errorf("a new upgrade must start at zero: %+v", got)
	}
}

func TestProgressNamesTheNodesAtWorkAndThePreflight(t *testing.T) {
	conditions := progressConditions()
	rel := &lifecyclev1alpha1.Release{Status: lifecyclev1alpha1.ReleaseStatus{Conditions: conditions}}
	setCondition(rel, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionFalse, lifecyclev1alpha1.UpgradeFailed, "registry down")

	got := computeProgress(progressInput{Conditions: rel.Status.Conditions, Phases: allPhases,
		Nodes: []corev1.Node{progressNode("cp1", true, false, progressOldK8s)}, Applying: []string{"worker2", "cp1", "cp1"}})

	if got.Phase != progressPhasePreflight || got.Percent != 0 {
		t.Errorf("blocked by the pre-flight: %+v", got)
	}
	if len(got.CurrentNodes) != 2 || got.CurrentNodes[0] != "cp1" || got.CurrentNodes[1] != "worker2" {
		t.Errorf("current nodes %v", got.CurrentNodes)
	}
}

func TestProgressOfAComponentConfigurationChange(t *testing.T) {
	rel := &lifecyclev1alpha1.Release{Status: lifecyclev1alpha1.ReleaseStatus{Version: "1.0.0"}}
	markNodePhasesApplied(rel, allPhases)
	initializePendingConditions(rel, allPhases)
	setCondition(rel, upgrade.PhaseLCM.ConditionType(), metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSucceeded, "done")

	got := computeProgress(progressInput{Conditions: rel.Status.Conditions, Phases: allPhases, ComponentsOnly: true,
		Nodes: []corev1.Node{progressNode("cp1", true, false, progressK8s), progressNode("worker1", false, false, progressK8s)}})

	// One of three steps (Lifecycle Manager, priority charts, charts); the nodes count no step and stay upgraded.
	if got.Percent != 33 || got.NodesUpgraded != 2 || got.NodesTotal != 2 || got.Phase != "ManifestResolved" {
		t.Errorf("unexpected progress %+v", got)
	}
}

// fakePreflight returns the outcomes that it is given, one per run, and repeats the last.
type fakePreflight struct {
	outcomes []*lifecyclev1alpha1.PreflightStatus
	runs     int
}

func (f *fakePreflight) Run(_ context.Context, rel *lifecyclev1alpha1.Release) *lifecyclev1alpha1.PreflightStatus {
	outcome := f.outcomes[min(f.runs, len(f.outcomes)-1)].DeepCopy()
	outcome.Version = rel.Spec.Version
	f.runs++
	return outcome
}

func TestPreflightBlocksTheUpgradeBeforeAnythingChanges(t *testing.T) {
	ctx := context.Background()
	const releaseName = "platform"

	rel := &lifecyclev1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: releaseName},
		Spec:       lifecyclev1alpha1.ReleaseSpec{Version: "1.2.0", Registry: "registry.example.com/release", DisableDrain: true},
		Status:     lifecyclev1alpha1.ReleaseStatus{Version: "1.1.0"},
	}
	phases := []upgrade.Phase{upgrade.PhaseOS, upgrade.PhaseKubernetes, upgrade.PhaseHelmCharts}
	setCondition(rel, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionFalse, lifecyclev1alpha1.UpgradePending, "waiting")
	initializePendingConditions(rel, phases)

	node := progressNode("cp1", true, false, progressOldK8s)
	fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), rel, &node)

	failed := &lifecyclev1alpha1.PreflightStatus{Checks: []lifecyclev1alpha1.PreflightCheck{
		{Name: lifecyclev1alpha1.PreflightCheckUpgradePath, State: lifecyclev1alpha1.PreflightUnknown, Message: "could not be checked"},
		{Name: lifecyclev1alpha1.PreflightCheckRegistryReachable, State: lifecyclev1alpha1.PreflightFailed, Message: "The release manifest registry.example.com/release:1.2.0 can not be read: no route to host"},
		{Name: lifecyclev1alpha1.PreflightCheckNodeDiskSpace, State: lifecyclev1alpha1.PreflightPassed, Message: "fine"},
	}}
	passed := &lifecyclev1alpha1.PreflightStatus{Passed: true, Checks: []lifecyclev1alpha1.PreflightCheck{
		{Name: lifecyclev1alpha1.PreflightCheckUpgradePath, State: lifecyclev1alpha1.PreflightPassed},
		{Name: lifecyclev1alpha1.PreflightCheckRegistryReachable, State: lifecyclev1alpha1.PreflightPassed},
		{Name: lifecyclev1alpha1.PreflightCheckNodeDiskSpace, State: lifecyclev1alpha1.PreflightPassed},
	}}
	checks := &fakePreflight{outcomes: []*lifecyclev1alpha1.PreflightStatus{failed, failed, passed}}

	done := &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded}
	var lcm, osPhase, kubernetes, charts []upgrade.Config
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
		Preflight: checks,
	}

	reconcileOnce := func() (reconcile.Result, *lifecyclev1alpha1.Release) {
		t.Helper()

		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: releaseName}})
		if err != nil {
			t.Fatal(err)
		}
		got := &lifecyclev1alpha1.Release{}
		if err = fakeClient.Get(ctx, client.ObjectKey{Name: releaseName}, got); err != nil {
			t.Fatal(err)
		}
		return result, got
	}

	// A check fails: nothing is started, and the status says why.
	for run := 1; run <= 2; run++ {
		result, got := reconcileOnce()

		if result.RequeueAfter != time.Minute {
			t.Errorf("run %d: the checks are made again after a minute, got %v", run, result.RequeueAfter)
		}
		if len(lcm)+len(osPhase)+len(kubernetes)+len(charts) != 0 {
			t.Fatalf("run %d: a phase of the upgrade ran although a check failed: lcm %d, os %d, kubernetes %d, charts %d",
				run, len(lcm), len(osPhase), len(kubernetes), len(charts))
		}
		if got.Status.Preflight == nil || got.Status.Preflight.Passed || got.Status.Preflight.Version != "1.2.0" || len(got.Status.Preflight.Checks) != 3 {
			t.Fatalf("run %d: status.preflight = %+v", run, got.Status.Preflight)
		}

		cond := apimeta.FindStatusCondition(got.Status.Conditions, lifecyclev1alpha1.ConditionPreflightPassed)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != lifecyclev1alpha1.UpgradeFailed ||
			cond.Message != "The upgrade does not start: RegistryReachable: The release manifest registry.example.com/release:1.2.0 can not be read: no route to host" {
			t.Errorf("run %d: PreflightPassed = %+v", run, cond)
		}

		applied := apimeta.FindStatusCondition(got.Status.Conditions, lifecyclev1alpha1.ConditionApplied)
		if applied == nil || applied.Status != metav1.ConditionFalse || applied.Reason != lifecyclev1alpha1.UpgradeFailed ||
			applied.Message != "Pre-flight checks failed, nothing was changed. "+cond.Message {
			t.Errorf("run %d: Applied = %+v", run, applied)
		}
		if got.Status.Version != "1.1.0" {
			t.Errorf("run %d: the applied version changed to %s", run, got.Status.Version)
		}
		if got.Status.Progress == nil || got.Status.Progress.Phase != progressPhasePreflight || got.Status.Progress.Percent != 0 {
			t.Errorf("run %d: progress = %+v", run, got.Status.Progress)
		}
	}

	// The cause is gone: the upgrade starts by itself.
	_, got := reconcileOnce()
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, lifecyclev1alpha1.ConditionPreflightPassed) || !got.Status.Preflight.Passed {
		t.Fatalf("the checks passed: %+v, %+v", got.Status.Preflight, got.Status.Conditions)
	}
	if len(lcm) != 1 || len(osPhase) != 1 || len(kubernetes) != 1 || len(charts) != 1 {
		t.Errorf("every phase runs once the checks passed: lcm %d, os %d, kubernetes %d, charts %d", len(lcm), len(osPhase), len(kubernetes), len(charts))
	}
	if got.Status.Version != "1.2.0" {
		t.Errorf("applied version %s", got.Status.Version)
	}

	// The checks are not made again for the same generation, and the progress ends at 100.
	_, got = reconcileOnce()
	if checks.runs != 3 {
		t.Errorf("the checks ran %d times, want 3", checks.runs)
	}
	if got.Status.Progress == nil || got.Status.Progress.Percent != 100 || got.Status.Progress.Phase != progressPhaseDone ||
		got.Status.Progress.Summary != "1 of 1 nodes upgraded (100%), phase Done" {
		t.Errorf("progress = %+v", got.Status.Progress)
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, lifecyclev1alpha1.ConditionApplied) {
		t.Errorf("Applied = %+v", apimeta.FindStatusCondition(got.Status.Conditions, lifecyclev1alpha1.ConditionApplied))
	}
}

func TestPreflightDoesNotHoldUpAnUpgradeThatHasStarted(t *testing.T) {
	rel := &lifecyclev1alpha1.Release{Spec: lifecyclev1alpha1.ReleaseSpec{Version: "1.2.0"}}
	phases := []upgrade.Phase{upgrade.PhaseOS, upgrade.PhaseKubernetes, upgrade.PhaseHelmCharts}
	initializePendingConditions(rel, phases)
	setCondition(rel, upgrade.PhaseOS.ConditionType(), metav1.ConditionFalse, lifecyclev1alpha1.UpgradeInProgress, "Plan is applying on cp1")

	checks := &fakePreflight{outcomes: []*lifecyclev1alpha1.PreflightStatus{{}}}
	reconciler := &ReleaseReconciler{Preflight: checks, Pipeline: upgrade.NewPipeline(
		recordingPhaseHandler{phase: upgrade.PhaseOS}, recordingPhaseHandler{phase: upgrade.PhaseKubernetes}, recordingPhaseHandler{phase: upgrade.PhaseHelmCharts})}

	if blocked := reconciler.runPreflight(context.Background(), rel); blocked || checks.runs != 0 {
		t.Fatalf("an upgrade that an older Lifecycle Manager started must go on unchecked: blocked %v, runs %d", blocked, checks.runs)
	}
	cond := apimeta.FindStatusCondition(rel.Status.Conditions, lifecyclev1alpha1.ConditionPreflightPassed)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != lifecyclev1alpha1.UpgradeSkipped {
		t.Errorf("PreflightPassed = %+v", cond)
	}
}

func TestProgressNamesTheNodesWhoseUpgradeJobFailed(t *testing.T) {
	conditions := progressConditions(upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved, upgrade.PhasePriorityHelmCharts.ConditionType())

	got := computeProgress(progressInput{Conditions: conditions, Phases: allPhases,
		Nodes:    []corev1.Node{progressNode("cp1", true, true, progressK8s), progressNode("worker1", false, false, progressOldK8s), progressNode("worker2", false, false, progressOldK8s)},
		Applying: []string{"worker1", "worker2"}, Failed: []string{"worker2", "worker2"}})

	if len(got.FailedNodes) != 1 || got.FailedNodes[0] != "worker2" {
		t.Errorf("failed nodes %v", got.FailedNodes)
	}
	if len(got.CurrentNodes) != 1 || got.CurrentNodes[0] != "worker1" {
		t.Errorf("a node with a failed job is not at work: %v", got.CurrentNodes)
	}
	if want := "0 of 3 nodes upgraded (22%), phase OS, an upgrade job failed on worker2"; got.Summary != want {
		t.Errorf("summary %q, want %q", got.Summary, want)
	}

	// Applied: nothing is failed any more.
	if applied := computeProgress(progressInput{Conditions: conditions, Phases: allPhases, Applied: true, Failed: []string{"worker2"}}); len(applied.FailedNodes) != 0 {
		t.Errorf("an applied release has no failed nodes: %v", applied.FailedNodes)
	}

	failed := &upgradecattlev1.Plan{Status: upgradecattlev1.PlanStatus{Conditions: []genericcondition.GenericCondition{
		{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: "JobFailed"}}}}
	running := &upgradecattlev1.Plan{Status: upgradecattlev1.PlanStatus{Conditions: []genericcondition.GenericCondition{
		{Type: string(upgradecattlev1.PlanComplete), Status: corev1.ConditionFalse, Reason: "SyncJob"}}}}
	if !planJobFailed(failed) || planJobFailed(running) || planJobFailed(&upgradecattlev1.Plan{}) {
		t.Error("only the reason JobFailed is a failed job")
	}
}
