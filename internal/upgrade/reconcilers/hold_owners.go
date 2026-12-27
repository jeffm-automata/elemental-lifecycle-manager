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

package reconcilers

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// Two parts of the Lifecycle Manager hold a node back from a plan with the same label,
// plan.upgrade.cattle.io/<plan>=disabled (the system-upgrade-controller's own way to skip a node), each with its own
// annotation naming the plan:
//
//   - the step guard (GuardStep, SpreadStepHoldAnnotation), so that a step of several nodes does not take every ready
//     replica of a Deployment;
//   - the move of the system-upgrade-controller (UpgradeControllerHoldAnnotation), so that the node the controller runs
//     on is upgraded last, after the controller was evicted from it.
//
// Both may hold the same node: the guard holds a node of a step and the controller runs on it, or each pass reads the
// nodes before the other's patch is seen. One label then stands for two holds, and the first that lets go must not
// remove it while the other still holds the node. In lab run L64 (1 + 3, worker concurrency 2) the guard let go of the
// worker the controller ran on while the controller move still held it: the plan took the node with the controller on
// it, the drain left the controller's pod alone (as it does by design) and the reboot stopped it without an eviction.
//
// holdOwner names one of them.
type holdOwner string

const (
	holdByStepGuard      holdOwner = "step guard"
	holdByControllerMove holdOwner = "system-upgrade-controller move"
)

// holdOwners returns who holds the node back from the plan now, by the annotations: the owners whose annotation names
// the plan. A guard hold that was let go ("<plan>/released") is no hold.
func holdOwners(node *corev1.Node, planName string) []holdOwner {
	var owners []holdOwner
	if node.Annotations[SpreadStepHoldAnnotation] == planName {
		owners = append(owners, holdByStepGuard)
	}
	if node.Annotations[UpgradeControllerHoldAnnotation] == planName {
		owners = append(owners, holdByControllerMove)
	}
	return owners
}

// heldByAnotherOwner reports whether somebody other than the given owner holds the node back from the plan, so that
// the disabled label stays when the given owner lets go.
func heldByAnotherOwner(node *corev1.Node, planName string, owner holdOwner) bool {
	return slices.ContainsFunc(holdOwners(node, planName), func(o holdOwner) bool { return o != owner })
}
