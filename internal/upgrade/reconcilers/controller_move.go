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
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	planbuilder "github.com/suse/elemental-lifecycle-manager/internal/plan"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// UpgradeControllerHoldAnnotation on a node names the OS plan for which the Lifecycle Manager keeps the node from
	// being taken (label plan.upgrade.cattle.io/<plan>=disabled) because the system-upgrade-controller runs on it.
	UpgradeControllerHoldAnnotation = "lifecycle.suse.com/upgrade-controller-hold"

	// UpgradeControllerMovingAnnotation on a node holds the time at which the Lifecycle Manager started to move the
	// system-upgrade-controller off it (it cordoned the node and asks for the eviction of the controller's pod).
	UpgradeControllerMovingAnnotation = "lifecycle.suse.com/upgrade-controller-moving"

	// UpgradeControllerCordonAnnotation on a node says that the Lifecycle Manager cordoned it for the move, and so
	// makes it schedulable again when the move ends. A node that was cordoned before is left cordoned.
	UpgradeControllerCordonAnnotation = "lifecycle.suse.com/upgrade-controller-cordon"

	// UpgradeControllerEvictedAnnotation on a node holds the time and the name of the pod of the
	// system-upgrade-controller that was evicted from it ("<RFC 3339 time> <pod>").
	UpgradeControllerEvictedAnnotation = "lifecycle.suse.com/upgrade-controller-evicted"

	// UpgradeControllerMoveAnnotation on an OS plan records what was done about the system-upgrade-controller for
	// the plan: a JSON list with one ControllerMove per node it was decided for (L59; L58 wrote one object, which is
	// still read). It is decided once per node: a node of the plan that the controller comes to run on later, and
	// that the plan has still to take, is held and the controller moved off it again.
	UpgradeControllerMoveAnnotation = "lifecycle.suse.com/upgrade-controller-move"

	// DefaultControllerMoveWait is how long the system-upgrade-controller has, from the start of its move, to run and
	// be ready on another node. After that the node is let go and upgraded with the controller on it, as before.
	DefaultControllerMoveWait = 5 * time.Minute

	envMoveUpgradeController = "ELEMENTAL_MOVE_UPGRADE_CONTROLLER"

	// cordonedByMove is the value of UpgradeControllerCordonAnnotation.
	cordonedByMove = "true"
)

// ControllerMove is what an OS plan keeps about the system-upgrade-controller and one node.
type ControllerMove struct {
	// Node is the node of the plan that the controller ran on.
	Node string `json:"node"`
	// Pod is the pod of the controller that was evicted.
	Pod string `json:"pod,omitempty"`
	// Moved says that the controller runs on another node now; To names it.
	Moved bool   `json:"moved"`
	To    string `json:"to,omitempty"`
	// Reason says why the controller was not moved.
	Reason string `json:"reason,omitempty"`
	// At is the time of the decision.
	At *metav1.Time `json:"at,omitempty"`
}

// ParseMoveUpgradeController reads ELEMENTAL_MOVE_UPGRADE_CONTROLLER (default true): whether the Lifecycle Manager moves
// the system-upgrade-controller off a node before an OS plan takes that node. A value that is not a boolean keeps the
// default and is returned as an error.
func ParseMoveUpgradeController(getenv func(string) string) (bool, error) {
	v := strings.TrimSpace(getenv(envMoveUpgradeController))
	if v == "" {
		return true, nil
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		return true, fmt.Errorf("%s=%q: %w", envMoveUpgradeController, v, err)
	}
	return enabled, nil
}

// rebootsNodes reports whether a plan of the given name reboots the nodes it takes: the OS upgrade plans, not the
// pre-pull plan.
func rebootsNodes(planName string) bool {
	return planbuilder.IsOS(planName) && !planbuilder.IsOSPrePull(planName)
}

// controllerGuard is the outcome of guardUpgradeController for one pass.
type controllerGuard struct {
	// note is added to the status of the plan.
	note string
	// inProgress: the plan is not complete, whatever the system-upgrade-controller says, because a node of it is
	// held or was let go and is not taken yet.
	inProgress bool
}

// guardUpgradeController keeps the pod of the system-upgrade-controller from being stopped by the reboot of its node
// without an eviction.
//
// The controller's drain leaves the controller's own pod alone by design (it adds the selector
// upgrade.cattle.io/controller DoesNotExist to every drain), so when an OS plan takes the node that the controller
// runs on, the reboot stops the controller with no eviction (lab run L57). Before that happens:
//
//   - the node gets the label plan.upgrade.cattle.io/<plan>=disabled, the controller's own way to skip a node (the
//     same as for a node held after a fallback, C59), and the annotation UpgradeControllerHoldAnnotation. This is done
//     before the plan is created, so the controller cannot take the node first. The node is upgraded last;
//   - once every other node of the plan is upgraded and none is being upgraded, the node is cordoned (unless it is
//     already) and the controller's pod is evicted through the eviction API, so that a PodDisruptionBudget is
//     respected and the eviction is recorded like those of a drain. Its Deployment starts a new pod, which the
//     scheduler places on another node, the node being cordoned;
//   - once the new pod is ready on another node, the cordon of the move is undone, the label is removed, and the
//     controller takes the node with a job as usual (its drain cordons it again). Until the job has upgraded the
//     node, the plan is reported in progress, also if the controller says it is complete;
//   - when no other node can run the controller (a single node, or nodes that its node selector, required node
//     affinity or tolerations exclude), nothing is held or evicted and the status says so. When the move does not end
//     within DefaultControllerMoveWait, the node is let go and the status says so as well: the upgrade goes on as
//     before rather than stop.
//
// Only a node that the plan has not upgraded and does not upgrade now is held: a node whose job runs is never given
// the label (the controller would remove its running job). Errors are logged and never fail the upgrade.
func (p *SUCPlanReconciler) guardUpgradeController(ctx context.Context, plan *upgradecattlev1.Plan, exists bool) controllerGuard {
	if !p.MoveUpgradeController || !rebootsNodes(plan.Name) {
		return controllerGuard{}
	}
	guard, err := p.guardUpgradeControllerOnce(ctx, plan, exists)
	if err != nil {
		log.FromContext(ctx).Info("Could not look after the system-upgrade-controller; the upgrade goes on", "plan", plan.Name, "error", err.Error())
	}
	return guard
}

// controllerScene is what one pass of guardUpgradeController looks at.
type controllerScene struct {
	plan     *upgradecattlev1.Plan
	exists   bool
	nodes    []corev1.Node
	selector labels.Selector
	base     labels.Selector
	held     []*corev1.Node
	// records are the nodes decided already for the plan.
	records []ControllerMove
}

// decided returns the record of a node decided already for the plan, nil when there is none.
func (s *controllerScene) decided(name string) *ControllerMove {
	for i := range s.records {
		if s.records[i].Node == name {
			return &s.records[i]
		}
	}
	return nil
}

// toTake: the plan has still to upgrade the node (it is in the plan's full selector, without the limit to the nodes
// that pulled the OS image, and not upgraded), or upgrades it now. A node kept away by somebody else (a fallback,
// C59) is not taken while that lasts and does not count.
func (s *controllerScene) toTake(node *corev1.Node) bool {
	if !s.base.Matches(labels.Set(node.Labels)) {
		return false
	}
	if s.applying(node) {
		return true
	}
	if s.upgraded(node) {
		return false
	}
	return !s.heldByOthers(node)
}

// heldByOthers: the node carries the plan's disabled label, and not for the system-upgrade-controller nor for the step
// guard. A hold of the step guard is shared (hold_owners.go): the controller's node is held for the controller as well,
// so that the guard letting it go does not let the plan take it with the controller on it (lab run L64 run B: the guard
// held the controller's node first, the controller move took it for somebody else's and did not hold it).
func (s *controllerScene) heldByOthers(node *corev1.Node) bool {
	return node.Labels[upgradeapi.LabelPlanName(s.plan.Name)] == planNodeDisabled && node.Annotations[UpgradeControllerHoldAnnotation] != s.plan.Name &&
		node.Annotations[SpreadStepHoldAnnotation] != s.plan.Name
}

// safeFor: a node the controller may be moved to: one the plan does not take (outside its full selector) or has
// upgraded, and that the plan does not upgrade now.
func (s *controllerScene) safeFor(node *corev1.Node) bool {
	if !s.base.Matches(labels.Set(node.Labels)) {
		return true
	}
	return s.upgraded(node) && !s.applying(node)
}

// upgraded: the plan has upgraded the node (its label holds the plan's hash).
func (s *controllerScene) upgraded(node *corev1.Node) bool {
	value := node.Labels[upgradeapi.LabelPlanName(s.plan.Name)]
	return value != "" && value != planNodeDisabled && (s.plan.Status.LatestHash == "" || value == s.plan.Status.LatestHash)
}

// applying: the plan upgrades the node now.
func (s *controllerScene) applying(node *corev1.Node) bool {
	hostname := node.Labels[corev1.LabelHostname]
	return slices.Contains(s.plan.Status.Applying, node.Name) || (hostname != "" && slices.Contains(s.plan.Status.Applying, hostname))
}

func (s *controllerScene) selects(node *corev1.Node) bool {
	return s.selector.Matches(labels.Set(node.Labels))
}

func (p *SUCPlanReconciler) guardUpgradeControllerOnce(ctx context.Context, plan *upgradecattlev1.Plan, exists bool) (controllerGuard, error) {
	nodes := &corev1.NodeList{}
	if err := p.List(ctx, nodes); err != nil {
		return controllerGuard{}, fmt.Errorf("listing the nodes: %w", err)
	}
	selector, base, err := planSelectors(plan)
	if err != nil {
		return controllerGuard{}, err
	}
	scene := &controllerScene{plan: plan, exists: exists, nodes: nodes.Items, selector: selector, base: base}
	for i := range nodes.Items {
		if nodes.Items[i].Annotations[UpgradeControllerHoldAnnotation] == plan.Name {
			scene.held = append(scene.held, &nodes.Items[i])
		}
	}

	scene.records = controllerMoveRecords(plan)
	decided, err := p.afterControllerDecisions(ctx, scene)
	if err != nil {
		return decided, err
	}

	controllers, err := p.upgradeControllerPods(ctx, plan.Namespace)
	if err != nil {
		return decided, err
	}
	ready, settled := readyController(controllers)

	if guard, ok, err := p.continueControllerMove(ctx, scene, ready, settled); ok || err != nil {
		return decided.and(guard), err
	}

	if ready == nil || !settled {
		// No controller, or one that is starting or stopping (somebody else moves it): look again later. A node held
		// for it stays held.
		return decided.and(controllerGuard{inProgress: len(scene.held) > 0}), nil
	}
	guard, err := p.holdOrMoveController(ctx, scene, ready)
	return decided.and(guard), err
}

// and combines the outcomes of two parts of one pass.
func (g controllerGuard) and(other controllerGuard) controllerGuard {
	return controllerGuard{note: g.note + other.note, inProgress: g.inProgress || other.inProgress}
}

// afterControllerDecisions looks at the nodes decided already for this plan: none of them is held any more. A node that
// was let go stays "in progress" until the controller has upgraded it, so that a plan that the controller called
// complete while the node was held (or that is still limited to the nodes that pulled the OS image) is not taken for
// done in the moment before the controller sees the node again.
func (p *SUCPlanReconciler) afterControllerDecisions(ctx context.Context, scene *controllerScene) (controllerGuard, error) {
	guard := controllerGuard{}
	kept := scene.held[:0]
	for _, node := range scene.held {
		if scene.decided(node.Name) == nil {
			kept = append(kept, node)
			continue
		}
		if err := p.releaseControllerHold(ctx, node); err != nil {
			return guard, err
		}
	}
	scene.held = kept
	for _, record := range scene.records {
		node := findNode(scene.nodes, record.Node)
		if node == nil || !scene.base.Matches(labels.Set(node.Labels)) || scene.upgraded(node) {
			continue
		}
		if !record.Moved {
			guard.note += fmt.Sprintf(" The system-upgrade-controller was not moved off node %s before its upgrade: %s.", record.Node, record.Reason)
		}
		guard.inProgress = true
		if !scene.applying(node) {
			guard.note += fmt.Sprintf(" Waiting for the system-upgrade-controller to take node %s.", record.Node)
		}
	}
	return guard, nil
}

// continueControllerMove handles a move under way (the node was cordoned and the controller's pod evicted, or its
// eviction asked for). ok is false when no move is under way.
func (p *SUCPlanReconciler) continueControllerMove(ctx context.Context, scene *controllerScene, ready *corev1.Pod, settled bool) (controllerGuard, bool, error) {
	for _, node := range scene.held {
		started, moving := annotationTime(node, UpgradeControllerMovingAnnotation)
		if !moving {
			continue
		}
		evictedPod := evictedPodName(node)
		runs := ready != nil && settled
		switch {
		case evictedPod != "" && runs && ready.Spec.NodeName != node.Name:
			// The controller runs on another node: the node may be taken now.
			if err := p.releaseControllerHold(ctx, node); err != nil {
				return controllerGuard{}, true, err
			}
			record := ControllerMove{Node: node.Name, Pod: evictedPod, Moved: true, To: ready.Spec.NodeName, At: &metav1.Time{Time: p.Now().UTC()}}
			if err := p.writeControllerMove(ctx, scene.plan, scene.exists, record); err != nil {
				return controllerGuard{}, true, err
			}
			log.FromContext(ctx).Info("The system-upgrade-controller runs on another node; its former node is upgraded now",
				"plan", scene.plan.Name, "node", node.Name, "evicted", evictedPod, "pod", ready.Name, "to", ready.Spec.NodeName)
			return controllerGuard{inProgress: true, note: fmt.Sprintf(" The system-upgrade-controller was moved off node %s (pod %s evicted) to node %s; node %s is upgraded now.",
				node.Name, evictedPod, ready.Spec.NodeName, node.Name)}, true, nil
		case p.Now().Sub(started) > DefaultControllerMoveWait:
			reason := fmt.Sprintf("it did not run on another node within %s", DefaultControllerMoveWait)
			guard, err := p.giveUpControllerMove(ctx, scene, node, evictedPod, reason)
			return guard, true, err
		case evictedPod == "" && runs && ready.Spec.NodeName == node.Name:
			// The eviction was refused before (a PodDisruptionBudget answers 429): ask again.
			if guard, done, err := p.evictController(ctx, node, ready); done || err != nil {
				return guard, true, err
			}
		}
		return controllerGuard{inProgress: true, note: fmt.Sprintf(" Moving the system-upgrade-controller off node %s before its upgrade (started %s).",
			node.Name, started.UTC().Format(time.RFC3339))}, true, nil
	}
	return controllerGuard{}, false, nil
}

// holdOrMoveController holds the node the ready controller runs on, if the plan is still to upgrade it, and moves the
// controller once that node is the last one left.
func (p *SUCPlanReconciler) holdOrMoveController(ctx context.Context, scene *controllerScene, ready *corev1.Pod) (controllerGuard, error) {
	target := findNode(scene.nodes, ready.Spec.NodeName)
	for _, node := range scene.held {
		if target == nil || node.Name != target.Name {
			// The controller is not (or no longer) on that node.
			if err := p.releaseControllerHold(ctx, node); err != nil {
				return controllerGuard{}, err
			}
		}
	}
	if target == nil || !scene.base.Matches(labels.Set(target.Labels)) || scene.upgraded(target) {
		return controllerGuard{}, nil
	}
	if scene.applying(target) {
		return controllerGuard{note: fmt.Sprintf(" The system-upgrade-controller runs on node %s, which is being upgraded already: it was not moved first.", target.Name)}, nil
	}
	if scene.heldByOthers(target) {
		// Kept away by somebody else (a fallback, C59): not ours.
		return controllerGuard{}, nil
	}
	if record := scene.decided(target.Name); record != nil {
		// Decided for this node already (it was let go, and the controller came back before the node was taken):
		// not held a second time, so that the two cannot chase each other.
		return controllerGuard{note: fmt.Sprintf(" The system-upgrade-controller runs on node %s again, which was let go for its upgrade already: it is not moved a second time.", target.Name)}, nil
	}
	if !anotherNodeCouldRun(scene.nodes, target.Name, &ready.Spec) {
		return controllerGuard{note: fmt.Sprintf(" The system-upgrade-controller runs on node %s and no other node can run it: it is not moved and stops while the node reboots.", target.Name)}, nil
	}

	if err := p.holdForController(ctx, target, scene.plan.Name); err != nil {
		return controllerGuard{}, err
	}

	// The node goes last: the other nodes of the plan are upgraded first, so that the controller is moved once, to a
	// node that is done (or that the plan does not take). They are counted over the plan's full selector: the first
	// control plane plan is limited at first to the nodes that pulled the OS image (R3FIX5), and a move while the
	// others were still to come put the controller on one of them, whose reboot then stopped it (lab run L58).
	othersLeft := slices.ContainsFunc(scene.nodes, func(node corev1.Node) bool {
		return node.Name != target.Name && scene.toTake(&node)
	})
	if othersLeft || len(scene.plan.Status.Applying) > 0 || !scene.selects(target) {
		return controllerGuard{inProgress: true, note: fmt.Sprintf(" Node %s is upgraded last: the system-upgrade-controller runs on it and is moved off it first.", target.Name)}, nil
	}

	if !scene.safeNodeFits(target.Name, &ready.Spec) {
		if anotherNodeFits(scene.nodes, target.Name, &ready.Spec) {
			// Only nodes the plan has still to upgrade (kept away by a fallback for now) could take it: wait rather
			// than move it onto a node whose reboot would stop it.
			return controllerGuard{inProgress: true, note: fmt.Sprintf(" Node %s is upgraded last: the system-upgrade-controller runs on it, and no node that is upgraded or outside the plan can take it yet.", target.Name)}, nil
		}
		return p.giveUpControllerMove(ctx, scene, target, "", "no other node was ready and schedulable for it")
	}
	return p.startControllerMove(ctx, target, ready)
}

// safeNodeFits reports whether a node other than the given one fits the controller (anotherNodeFits) and is safe for it
// (safeFor).
func (s *controllerScene) safeNodeFits(except string, spec *corev1.PodSpec) bool {
	safe := slices.DeleteFunc(slices.Clone(s.nodes), func(node corev1.Node) bool { return !s.safeFor(&node) })
	return anotherNodeFits(safe, except, spec)
}

// startControllerMove cordons the node (unless it is cordoned already) and evicts the controller's pod.
func (p *SUCPlanReconciler) startControllerMove(ctx context.Context, node *corev1.Node, controller *corev1.Pod) (controllerGuard, error) {
	patch := client.MergeFrom(node.DeepCopy())
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[UpgradeControllerMovingAnnotation] = p.Now().UTC().Format(time.RFC3339)
	if !node.Spec.Unschedulable {
		node.Spec.Unschedulable = true
		node.Annotations[UpgradeControllerCordonAnnotation] = cordonedByMove
	}
	if err := p.Patch(ctx, node, patch); err != nil {
		return controllerGuard{}, fmt.Errorf("cordoning node %q to move the system-upgrade-controller: %w", node.Name, err)
	}
	guard, done, err := p.evictController(ctx, node, controller)
	if done || err != nil {
		return guard, err
	}
	return controllerGuard{inProgress: true, note: fmt.Sprintf(" Moving the system-upgrade-controller off node %s before its upgrade: its eviction was refused for now and is asked again.", node.Name)}, nil
}

// evictController evicts the controller's pod and notes it on the node. done is false when the eviction was refused
// for now (it is asked again on the next pass).
func (p *SUCPlanReconciler) evictController(ctx context.Context, node *corev1.Node, controller *corev1.Pod) (controllerGuard, bool, error) {
	eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: controller.Namespace, Name: controller.Name}}
	if err := p.SubResource("eviction").Create(ctx, controller, eviction); err != nil && !apierrors.IsNotFound(err) {
		log.FromContext(ctx).Info("The eviction of the system-upgrade-controller was refused; it is asked again",
			"node", node.Name, "pod", controller.Name, "error", err.Error())
		return controllerGuard{}, false, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[UpgradeControllerEvictedAnnotation] = p.Now().UTC().Format(time.RFC3339) + " " + controller.Name
	if err := p.Patch(ctx, node, patch); err != nil {
		return controllerGuard{}, true, fmt.Errorf("noting the eviction of the system-upgrade-controller on node %q: %w", node.Name, err)
	}
	log.FromContext(ctx).Info("Evicted the system-upgrade-controller from the node it runs on, before that node is upgraded",
		"node", node.Name, "pod", controller.Name)
	return controllerGuard{inProgress: true, note: fmt.Sprintf(" Moving the system-upgrade-controller off node %s before its upgrade: pod %s evicted, waiting for it to run on another node.",
		node.Name, controller.Name)}, true, nil
}

// giveUpControllerMove lets the node go without a move and records why.
func (p *SUCPlanReconciler) giveUpControllerMove(ctx context.Context, scene *controllerScene, node *corev1.Node, pod, reason string) (controllerGuard, error) {
	plan := scene.plan
	if err := p.releaseControllerHold(ctx, node); err != nil {
		return controllerGuard{}, err
	}
	record := ControllerMove{Node: node.Name, Pod: pod, Reason: reason, At: &metav1.Time{Time: p.Now().UTC()}}
	if err := p.writeControllerMove(ctx, plan, scene.exists, record); err != nil {
		return controllerGuard{}, err
	}
	log.FromContext(ctx).Info("The system-upgrade-controller is not moved; the node is upgraded with it", "plan", plan.Name, "node", node.Name, "reason", reason)
	return controllerGuard{inProgress: true, note: fmt.Sprintf(" The system-upgrade-controller was not moved off node %s before its upgrade: %s.", node.Name, reason)}, nil
}

// holdForController keeps the plan from taking the node.
func (p *SUCPlanReconciler) holdForController(ctx context.Context, node *corev1.Node, planName string) error {
	label := upgradeapi.LabelPlanName(planName)
	if node.Labels[label] == planNodeDisabled && node.Annotations[UpgradeControllerHoldAnnotation] == planName {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Labels[label] = planNodeDisabled
	node.Annotations[UpgradeControllerHoldAnnotation] = planName
	if err := p.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("keeping plan %q from node %q while the system-upgrade-controller runs on it: %w", planName, node.Name, err)
	}
	log.FromContext(ctx).Info("The node the system-upgrade-controller runs on is upgraded last", "plan", planName, "node", node.Name)
	return nil
}

// releaseControllerHold undoes what holdForController and startControllerMove did to the node.
func (p *SUCPlanReconciler) releaseControllerHold(ctx context.Context, node *corev1.Node) error {
	planName := node.Annotations[UpgradeControllerHoldAnnotation]
	patch := client.MergeFrom(node.DeepCopy())
	// L64: the label stays while the step guard still holds the node for the same plan (hold_owners.go).
	if planName != "" && node.Labels[upgradeapi.LabelPlanName(planName)] == planNodeDisabled &&
		!heldByAnotherOwner(node, planName, holdByControllerMove) {
		delete(node.Labels, upgradeapi.LabelPlanName(planName))
	}
	if node.Annotations[UpgradeControllerCordonAnnotation] == cordonedByMove {
		node.Spec.Unschedulable = false
	}
	for _, key := range []string{UpgradeControllerHoldAnnotation, UpgradeControllerMovingAnnotation, UpgradeControllerCordonAnnotation, UpgradeControllerEvictedAnnotation} {
		delete(node.Annotations, key)
	}
	if err := p.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("letting plan %q take node %q: %w", planName, node.Name, err)
	}
	return nil
}

// writeControllerMove records the decision for one node on the plan (or on the plan about to be created), beside those
// for other nodes; a record for the same node is replaced.
func (p *SUCPlanReconciler) writeControllerMove(ctx context.Context, plan *upgradecattlev1.Plan, exists bool, record ControllerMove) error {
	records := slices.DeleteFunc(controllerMoveRecords(plan), func(r ControllerMove) bool { return r.Node == record.Node })
	data, err := json.Marshal(append(records, record))
	if err != nil {
		return err
	}
	patch := client.MergeFrom(plan.DeepCopy())
	if plan.Annotations == nil {
		plan.Annotations = map[string]string{}
	}
	plan.Annotations[UpgradeControllerMoveAnnotation] = string(data)
	if !exists {
		return nil
	}
	if err := p.Patch(ctx, plan, patch); err != nil {
		return fmt.Errorf("recording the move of the system-upgrade-controller on plan %q: %w", plan.Name, err)
	}
	return nil
}

// controllerMoveRecords reads the decisions of a plan, one per node: a JSON list, or the single object L58 wrote. An
// annotation that cannot be read gives none.
func controllerMoveRecords(plan *upgradecattlev1.Plan) []ControllerMove {
	value := strings.TrimSpace(plan.Annotations[UpgradeControllerMoveAnnotation])
	if value == "" {
		return nil
	}
	var records []ControllerMove
	if strings.HasPrefix(value, "[") {
		if err := json.Unmarshal([]byte(value), &records); err != nil {
			return nil
		}
	} else {
		record := ControllerMove{}
		if err := json.Unmarshal([]byte(value), &record); err != nil {
			return nil
		}
		records = []ControllerMove{record}
	}
	return slices.DeleteFunc(records, func(r ControllerMove) bool { return r.Node == "" })
}

// upgradeControllerPods lists the pods of the system-upgrade-controller itself in the namespace of the plans: they
// carry the label upgrade.cattle.io/controller and, unlike the pods of its jobs, no upgrade.cattle.io/plan.
func (p *SUCPlanReconciler) upgradeControllerPods(ctx context.Context, namespace string) ([]corev1.Pod, error) {
	reader := p.PodReader
	if reader == nil {
		reader = p.Client
	}
	hasController, err := labels.NewRequirement(upgradeapi.LabelController, selection.Exists, nil)
	if err != nil {
		return nil, err
	}
	noPlan, err := labels.NewRequirement(upgradeapi.LabelPlan, selection.DoesNotExist, nil)
	if err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*hasController, *noPlan)}); err != nil {
		return nil, fmt.Errorf("listing the pods of the system-upgrade-controller: %w", err)
	}
	out := pods.Items[:0]
	for _, pod := range pods.Items {
		if owner := metav1.GetControllerOf(&pod); owner != nil && owner.Kind == "Job" {
			continue
		}
		out = append(out, pod)
	}
	return out, nil
}

// readyController returns the newest ready pod of the controller, and whether no other pod of it is starting or
// stopping.
func readyController(pods []corev1.Pod) (*corev1.Pod, bool) {
	ready, unsettled := classifyPods(pods)
	if len(ready) == 0 {
		return nil, false
	}
	return newestPod(ready), unsettled == 0 && len(ready) == 1
}

// planSelectors returns the node selector of a plan and the same without a limit to named hosts (the scope of the
// first plan while the OS image is pulled in advance): a node within the second may join the plan later.
func planSelectors(plan *upgradecattlev1.Plan) (labels.Selector, labels.Selector, error) {
	if plan.Spec.NodeSelector == nil {
		return labels.Everything(), labels.Everything(), nil
	}
	selector, err := metav1.LabelSelectorAsSelector(plan.Spec.NodeSelector)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing the node selector of plan %q: %w", plan.Name, err)
	}
	unlimited := plan.Spec.NodeSelector.DeepCopy()
	unlimited.MatchExpressions = slices.DeleteFunc(unlimited.MatchExpressions, func(r metav1.LabelSelectorRequirement) bool {
		return r.Key == corev1.LabelHostname && r.Operator == metav1.LabelSelectorOpIn
	})
	base, err := metav1.LabelSelectorAsSelector(unlimited)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing the node selector of plan %q: %w", plan.Name, err)
	}
	return selector, base, nil
}

func findNode(nodes []corev1.Node, name string) *corev1.Node {
	for i := range nodes {
		if nodes[i].Name == name {
			return &nodes[i]
		}
	}
	return nil
}

func annotationTime(node *corev1.Node, key string) (time.Time, bool) {
	value, ok := node.Annotations[key]
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		// Unreadable: taken as long ago, so that the move ends.
		return time.Time{}, true
	}
	return t, true
}

func evictedPodName(node *corev1.Node) string {
	_, pod, _ := strings.Cut(node.Annotations[UpgradeControllerEvictedAnnotation], " ")
	return pod
}

// transientTaints are put on a node for a while (a cordon, a node that is not ready); they do not say whether the
// node can run the controller at all.
var transientTaints = []string{
	corev1.TaintNodeUnschedulable, corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable,
}

// anotherNodeCouldRun reports whether a node other than the given one could run pods of the given spec at all: its
// taints (other than transient ones) are tolerated and it matches their node selector and required node affinity.
// Readiness and cordons are not considered: another node may be cordoned for its own upgrade for a while.
func anotherNodeCouldRun(nodes []corev1.Node, except string, spec *corev1.PodSpec) bool {
	for i := range nodes {
		node := &nodes[i]
		if node.Name == except {
			continue
		}
		taints := slices.DeleteFunc(slices.Clone(node.Spec.Taints), func(t corev1.Taint) bool { return slices.Contains(transientTaints, t.Key) })
		if tolerates(spec.Tolerations, taints) && matchesNodeAffinity(spec, node) {
			return true
		}
	}
	return false
}
