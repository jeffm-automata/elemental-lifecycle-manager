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
	"fmt"
	"slices"
	"strings"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
)

// progressPhaseDone is the phase that the progress names once the release is applied.
const progressPhaseDone = "Done"

// progressPhasePreflight is the phase that the progress names while the checks before the upgrade have not passed.
const progressPhasePreflight = "Preflight"

// progressInput is what the progress of an upgrade is computed from.
type progressInput struct {
	// Conditions of the Release, of its current generation.
	Conditions []metav1.Condition
	// Phases of the upgrade pipeline in the order in which they run. The Lifecycle Manager phase runs before them.
	Phases []upgrade.Phase
	// Applied is set when the target version of the Release is applied.
	Applied bool
	// ComponentsOnly is set when no node is visited: only the configuration of the components is reconciled.
	ComponentsOnly bool
	// Nodes of the cluster.
	Nodes []corev1.Node
	// KubernetesVersion is the target Kubernetes version. Empty while the release manifest is not resolved.
	KubernetesVersion string
	// OSPlans holds the operating system upgrade plans of the target version by name, when they exist.
	OSPlans map[string]*upgradecattlev1.Plan
	// OSControlPlanePlan and OSWorkerPlan name the plan that upgrades the operating system of a node of that kind.
	OSControlPlanePlan, OSWorkerPlan string
	// Applying names the nodes that an upgrade job of the target version is running on.
	Applying []string
	// Failed names the nodes of the plans of the target version whose job has failed.
	Failed []string
	// Previous is the progress that was reported before for the same generation of the Release.
	Previous *lifecyclev1alpha1.ReleaseProgress
	// Replaced is set for the Replace strategy: the names of the nodes that are replaced (reconcilers.ReplacedNodes).
	// A node then counts both of its steps when it is in it, and none otherwise, whatever its kubelet says.
	Replaced map[string]bool
}

// computeProgress returns how far an upgrade has come. See lifecyclev1alpha1.ReleaseProgress for the rule.
func computeProgress(in progressInput) *lifecyclev1alpha1.ReleaseProgress {
	isTrue := func(conditionType string) bool {
		return apimeta.IsStatusConditionTrue(in.Conditions, conditionType)
	}

	total, done := 0, 0

	// The phases that do not visit nodes count one step each.
	steps := []upgrade.Phase{upgrade.PhaseLCM}
	for _, phase := range in.Phases {
		if !phase.VisitsNodes() {
			steps = append(steps, phase)
		}
	}
	for _, phase := range steps {
		total++
		if isTrue(phase.ConditionType()) {
			done++
		}
	}

	// Every node counts two steps: its operating system, and its Kubernetes distribution.
	osPhaseDone := isTrue(upgrade.PhaseOS.ConditionType())
	kubernetesPhaseDone := isTrue(upgrade.PhaseKubernetes.ConditionType())

	nodesUpgraded := 0
	for i := range in.Nodes {
		node := &in.Nodes[i]

		osDone := osPhaseDone || nodeOSUpgraded(node, in)
		kubernetesDone := kubernetesPhaseDone ||
			(in.KubernetesVersion != "" && reconcilers.KubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, in.KubernetesVersion))
		if in.Replaced != nil {
			// The operating system phase is skipped for this strategy; a node is done when it is a replaced one.
			osDone = kubernetesPhaseDone || in.Replaced[node.Name]
			kubernetesDone = osDone
		}

		if !in.ComponentsOnly {
			total += 2
			if osDone {
				done++
			}
			if kubernetesDone {
				done++
			}
		}

		if in.Applied || in.ComponentsOnly || (osDone && kubernetesDone) {
			nodesUpgraded++
		}
	}

	percent := 0
	if total > 0 {
		percent = done * 100 / total
	}
	if in.Applied {
		percent = 100
	} else if percent > 99 {
		// 100 means applied, and nothing else.
		percent = 99
	}

	progress := &lifecyclev1alpha1.ReleaseProgress{
		Percent:       int32(percent),
		NodesUpgraded: int32(nodesUpgraded),
		NodesTotal:    int32(len(in.Nodes)),
		Phase:         progressPhase(in),
	}

	if !in.Applied {
		progress.CurrentNodes = slices.Clone(in.Applying)
		slices.Sort(progress.CurrentNodes)
		progress.CurrentNodes = slices.Compact(progress.CurrentNodes)

		progress.FailedNodes = slices.Clone(in.Failed)
		slices.Sort(progress.FailedNodes)
		progress.FailedNodes = slices.Compact(progress.FailedNodes)
		// A node with a failed job is not one that is being worked on.
		progress.CurrentNodes = slices.DeleteFunc(progress.CurrentNodes, func(node string) bool {
			return slices.Contains(progress.FailedNodes, node)
		})
	}

	// What was reported for this generation is not taken back: a node that joins during an upgrade adds steps,
	// and a plan that is recreated for a retry loses its mark on the nodes for a moment.
	if in.Previous != nil {
		progress.Percent = max(progress.Percent, in.Previous.Percent)
		if !in.Applied && progress.Percent > 99 {
			progress.Percent = 99
		}
		progress.NodesUpgraded = min(max(progress.NodesUpgraded, in.Previous.NodesUpgraded), progress.NodesTotal)
	}

	progress.Summary = fmt.Sprintf("%d of %d nodes upgraded (%d%%), phase %s",
		progress.NodesUpgraded, progress.NodesTotal, progress.Percent, progress.Phase)
	if len(progress.FailedNodes) > 0 {
		progress.Summary += ", an upgrade job failed on " + strings.Join(progress.FailedNodes, ", ")
	}
	if in.ComponentsOnly {
		progress.Summary = fmt.Sprintf("%d%% of the component configuration reconciled, phase %s; no node is upgraded", progress.Percent, progress.Phase)
	}

	return progress
}

// nodeOSUpgraded reports whether the operating system upgrade plan of the target version has finished on the node.
// The system-upgrade-controller labels a node with the hash of a plan when the job of that plan succeeded on it.
func nodeOSUpgraded(node *corev1.Node, in progressInput) bool {
	planName := in.OSWorkerPlan
	if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; isControlPlane {
		planName = in.OSControlPlanePlan
	}

	p, ok := in.OSPlans[planName]
	if !ok || p.Status.LatestHash == "" {
		return false
	}

	return node.Labels[upgradeapi.LabelPlanName(planName)] == p.Status.LatestHash
}

// planJobFailed reports whether a job of the given plan has failed, as SUC records it on the plan.
func planJobFailed(p *upgradecattlev1.Plan) bool {
	for _, cond := range p.Status.Conditions {
		if cond.Type == string(upgradecattlev1.PlanComplete) && cond.Status == corev1.ConditionFalse && cond.Reason == "JobFailed" {
			return true
		}
	}
	return false
}

// progressPhase names the step that the upgrade is at: the first one whose condition is not true.
func progressPhase(in progressInput) string {
	if in.Applied {
		return progressPhaseDone
	}

	if cond := apimeta.FindStatusCondition(in.Conditions, lifecyclev1alpha1.ConditionPreflightPassed); cond != nil && cond.Status != metav1.ConditionTrue {
		return progressPhasePreflight
	}

	conditionTypes := []string{upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved}
	for _, phase := range in.Phases {
		conditionTypes = append(conditionTypes, phase.ConditionType())
	}

	for _, conditionType := range conditionTypes {
		if !apimeta.IsStatusConditionTrue(in.Conditions, conditionType) {
			return strings.TrimSuffix(conditionType, "Upgraded")
		}
	}

	return progressPhaseDone
}

// updateProgress writes how far the upgrade has come to the status of the Release. config is nil while the
// release manifest is not resolved. A failure to read the cluster leaves the progress as it was.
func (r *ReleaseReconciler) updateProgress(ctx context.Context, release *lifecyclev1alpha1.Release, config *upgrade.Config) {
	if release.Status.ObservedGeneration != release.Generation {
		return
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		log.FromContext(ctx).Error(err, "Progress not updated: listing nodes")
		return
	}

	phases := r.Pipeline.Phases()
	in := progressInput{
		Conditions: release.Status.Conditions,
		Phases:     phases,
		Applied: release.Status.Version == release.Spec.Version &&
			apimeta.IsStatusConditionTrue(release.Status.Conditions, lifecyclev1alpha1.ConditionApplied),
		ComponentsOnly: componentsOnly(release, phases),
		Nodes:          nodes.Items,
		Previous:       release.Status.Progress,
	}

	if config != nil && !in.ComponentsOnly {
		if config.Kubernetes != nil {
			in.KubernetesVersion = config.Kubernetes.Version
		}
		if config.OS != nil {
			in.OSControlPlanePlan = plan.OSPlanName(config.OS.Version, true)
			in.OSWorkerPlan = plan.OSPlanName(config.OS.Version, false)
		}

		planList := &upgradecattlev1.PlanList{}
		if err := r.List(ctx, planList,
			client.InNamespace(plan.Namespace),
			client.MatchingLabels{
				lifecyclev1alpha1.ReleaseNameLabel:    release.Name,
				lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(config.ReleaseVersion),
			},
		); err != nil {
			log.FromContext(ctx).Error(err, "Progress not updated: listing plans")
			return
		}

		if config.ReplaceNodes() && in.KubernetesVersion != "" {
			in.Replaced = map[string]bool{}
			osImage := ""
			var answers map[string]nodeprobe.Result
			if r.NodesAsked && config.OS != nil {
				osImage = config.OS.Image
				stored, err := reconcilers.StoredProbeAnswers(ctx, r.Client, release.Namespace, config.ReleaseVersion)
				if err != nil {
					log.FromContext(ctx).Error(err, "Progress not updated: reading the answers of the nodes")
					return
				}
				answers = stored
			}
			for _, name := range reconcilers.ReplacedNodes(nodes.Items, answers, in.KubernetesVersion, osImage) {
				in.Replaced[name] = true
			}
		}

		in.OSPlans = map[string]*upgradecattlev1.Plan{}
		for i := range planList.Items {
			p := &planList.Items[i]
			if plan.IsOSPrePull(p.Name) || plan.IsNodeProbe(p.Name) {
				// Pulls an image on every node at once, or asks the nodes what they run: upgrades nothing.
				continue
			}
			in.OSPlans[p.Name] = p
			if planJobFailed(p) {
				// SUC keeps the nodes of a failed job in the list of nodes that the plan is applied on.
				in.Failed = append(in.Failed, p.Status.Applying...)
			}
			in.Applying = append(in.Applying, p.Status.Applying...)
		}
	}

	release.Status.Progress = computeProgress(in)
}
