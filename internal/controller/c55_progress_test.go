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
	"testing"

	corev1 "k8s.io/api/core/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
)

// L49: during a replacement that keeps the Kubernetes version the progress said "3 of 3 nodes upgraded" before a
// machine was replaced, because every old kubelet runs the target version. For the Replace strategy a node now counts
// only when it is a replaced one (reconcilers.ReplacedNodes), and the skipped operating system phase gives no step.
func TestProgressOfAReplacementCountsReplacedNodesOnly(t *testing.T) {
	conditions := progressConditions(upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved,
		upgrade.PhasePriorityHelmCharts.ConditionType(), upgrade.PhaseOS.ConditionType())
	const first = "replaced-cp1"
	nodes := []corev1.Node{progressNode(first, true, false, progressK8s), progressNode("replaced-cp2", true, false, progressK8s),
		progressNode("replaced-cp3", true, false, progressK8s)}

	in := progressInput{Conditions: conditions, Phases: allPhases, Nodes: nodes, KubernetesVersion: progressK8s, Replaced: map[string]bool{}}
	got := computeProgress(in)
	if got.NodesUpgraded != 0 || got.Percent >= 50 {
		t.Errorf("no machine replaced yet: %d of %d nodes, %d%%", got.NodesUpgraded, got.NodesTotal, got.Percent)
	}

	in.Replaced = map[string]bool{first: true}
	in.Previous = got
	if got = computeProgress(in); got.NodesUpgraded != 1 {
		t.Errorf("one machine replaced: %+v", got)
	}

	// The same nodes without the Replace strategy count by their kubelet, as before.
	in.Replaced, in.Previous = nil, nil
	if got = computeProgress(in); got.NodesUpgraded != 3 {
		t.Errorf("in place, by kubelet: %+v", got)
	}
}
