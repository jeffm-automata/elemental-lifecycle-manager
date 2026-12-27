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
	"fmt"
	"slices"
	"strings"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
)

// SpreadStepHoldAnnotation on a node names the upgrade plan that the Lifecycle Manager keeps from taking the node
// (label plan.upgrade.cattle.io/<plan>=disabled) in the same step as other nodes of the plan, so that a Deployment
// keeps a ready replica while those are upgraded. Once the node is let go the value becomes "<plan>/released" and
// stays until the plan has upgraded the node, so that the plan is not taken for complete in between.
const SpreadStepHoldAnnotation = "lifecycle.suse.com/spread-step-hold"

// stepReleased is the suffix of SpreadStepHoldAnnotation on a node that was held and let go.
const stepReleased = "/released"

// stepMaxMoves is the number of replicas of one Deployment that GuardStep evicts before one step of a plan. One move
// that works ends the risk: the replacement runs outside the step, and the Deployment is no longer at risk. When the
// Deployment is still at risk once the replacement is ready, the scheduler has placed it on a node of the step again,
// and it sees the same nodes on the next try. In lab run L64 (1 + 3, worker concurrency 2: every worker in the step)
// the guard moved cluster DNS and the probes three times each between the workers, 9 evictions in 3 rounds per run,
// and then held a node back all the same. The guard now holds a node back after the first move that did not help.
const stepMaxMoves = 1

// StepGuard is the outcome of Spreader.GuardStep for one plan.
type StepGuard struct {
	// Hold is reported instead of creating the plan, while replicas are moved off the nodes it would take together.
	Hold *upgrade.PhaseStatus
	// Note is added to the status of the plan.
	Note string
	// InProgress: the plan is not complete, whatever the system-upgrade-controller says, because a node of it is held
	// back, or was let go and has not been upgraded yet.
	InProgress bool
}

// stepRisk is a Deployment whose ready replicas all run on nodes that one step of a plan may take together.
type stepRisk struct {
	key   types.NamespacedName
	spec  *corev1.PodSpec
	ready []*corev1.Pod
	// nodes are the nodes of the ready replicas, sorted, without repeats.
	nodes []string
	// waiting describes why the Deployment is not moved now (a rollout, a replica starting or stopping); empty when
	// it may be moved.
	waiting string
}

// stepMoveKey names the moves made for one Deployment before a step of one plan. The moves are kept per plan: the
// guard runs for every plan of a phase in one pass, and a plan that takes one node at a time must not make the guard
// forget a move made for the next plan (lab run L62: the control plane plan's pass forgot the move made for the worker
// plan a moment before, and the worker plan was created while the moved replica was still starting).
type stepMoveKey struct {
	plan       string
	deployment types.NamespacedName
}

// stepScene is what one pass of GuardStep looks at for one plan.
type stepScene struct {
	scene  *controllerScene
	name   string
	nodes  []corev1.Node
	inStep map[string]bool
	mine   []*corev1.Node
}

// heldByOthers: the node carries the plan's disabled label, and not for this guard (the system-upgrade-controller
// move, a fallback).
func (s *stepScene) heldByOthers(node *corev1.Node) bool {
	return node.Labels[upgradeapi.LabelPlanName(s.name)] == planNodeDisabled && node.Annotations[SpreadStepHoldAnnotation] != s.name
}

func (s *stepScene) applying(name string) bool {
	node := findNode(s.nodes, name)
	return node != nil && s.scene.applying(node)
}

func (s *stepScene) isMine(name string) bool {
	return slices.ContainsFunc(s.mine, func(node *corev1.Node) bool { return node.Name == name })
}

// GuardStep keeps a plan that takes several nodes at a time (its concurrency is above 1, e.g. a worker concurrency of
// 2) from taking, in one step, every node that runs the ready replicas of a Deployment.
//
// The Spreader's moves (Spread) only look at one node: they help when nodes are taken one at a time. With a
// concurrency of N the unit that is cordoned, drained and rebooted together is up to N nodes. In lab run L61 (3 + 2,
// worker concurrency 2) both replicas of cluster DNS and of Rancher's webhook ran on the two workers, which were
// drained in the same seconds: cluster DNS had no ready replica for 32 s. Neither has a PodDisruptionBudget.
//
// The nodes a step may take are those the plan selects and has not upgraded (or upgrades now), less those kept away
// by somebody else. A Deployment is at risk when it wants two replicas or more, at least two are ready, and the
// nodes of its ready replicas are all among them and no more than the concurrency. Every Deployment of the cluster is
// looked at, not only those of Spreader.Deployments: a single drained node never takes all replicas of a Deployment
// that runs on two nodes, a step of two nodes can.
//
// For each Deployment at risk, in this order:
//
//  1. Move: the newest ready replica is evicted (the eviction API, so a PodDisruptionBudget is respected), when a node
//     outside the step can run it, once (stepMaxMoves). A plan that does not exist yet is not created while a move is
//     under way, for at most Spreader.Wait.
//  2. Group: when it cannot be moved (no node outside the step can run it, the replacement of the move came back to a
//     node of the step, or the wait is over), one node of its replicas that the plan is not upgrading is held back from the plan with the plan's
//     disabled label (the system-upgrade-controller's own way to skip a node) and SpreadStepHoldAnnotation. The plan
//     takes its other nodes first, at its full concurrency. The node is let go as soon as letting it go puts no
//     Deployment at risk, e.g. after a replica was evicted from a node of the step and started elsewhere.
//
// It never blocks the plan: when the plan has nothing left to take but held nodes and upgrades none, one held node is
// let go (the first by name) and the status says so. A Deployment whose replicas all run on nodes being upgraded
// already cannot be helped and is named in the status. Errors are logged and never fail the upgrade.
func (s *Spreader) GuardStep(ctx context.Context, desired *upgradecattlev1.Plan) StepGuard {
	if s == nil || desired == nil {
		return StepGuard{}
	}
	guard, err := s.guardStep(ctx, desired)
	if err != nil {
		log.FromContext(ctx).Info("Could not keep the replicas of Deployments out of a step of the plan; the upgrade goes on",
			"plan", desired.Name, "error", err.Error())
	}
	return guard
}

func (s *Spreader) guardStep(ctx context.Context, desired *upgradecattlev1.Plan) (StepGuard, error) {
	plan := &upgradecattlev1.Plan{}
	exists := true
	if err := s.Client.Get(ctx, client.ObjectKeyFromObject(desired), plan); err != nil {
		if !apierrors.IsNotFound(err) {
			return StepGuard{}, fmt.Errorf("retrieving plan %q: %w", desired.Name, err)
		}
		plan, exists = desired, false
	}

	nodes := &corev1.NodeList{}
	if err := s.Client.List(ctx, nodes); err != nil {
		return StepGuard{}, fmt.Errorf("listing the nodes: %w", err)
	}
	selector, base, err := planSelectors(plan)
	if err != nil {
		return StepGuard{}, err
	}
	scene := &stepScene{
		scene: &controllerScene{plan: plan, exists: exists, nodes: nodes.Items, selector: selector, base: base},
		name:  desired.Name, nodes: nodes.Items, inStep: map[string]bool{},
	}

	guard := StepGuard{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		switch node.Annotations[SpreadStepHoldAnnotation] {
		case desired.Name:
			scene.mine = append(scene.mine, node)
		case desired.Name + stepReleased:
			if !base.Matches(labels.Set(node.Labels)) || scene.scene.upgraded(node) {
				if err := s.forgetStepHold(ctx, node); err != nil {
					return guard, err
				}
				continue
			}
			guard.InProgress = true
		}
		if base.Matches(labels.Set(node.Labels)) &&
			(scene.scene.applying(node) || (!scene.scene.upgraded(node) && !scene.heldByOthers(node))) {
			scene.inStep[node.Name] = true
		}
	}

	concurrency := desired.Spec.Concurrency
	var risks []stepRisk
	if concurrency > 1 {
		if risks, err = s.stepRisks(ctx, scene.inStep, concurrency); err != nil {
			return guard, err
		}
	}
	s.forgetStepMoves(desired.Name, risks)
	if len(risks) == 0 {
		s.clearStepWait(desired.Name)
		return guard, s.letGo(ctx, scene, nil, &guard)
	}

	// 1. Move.
	outside := slices.DeleteFunc(slices.Clone(nodes.Items), func(node corev1.Node) bool { return scene.inStep[node.Name] })
	var moving []string
	for i := range risks {
		if description, ok := s.moveOutOfStep(ctx, desired.Name, &risks[i], outside); ok {
			moving = append(moving, description)
		}
	}
	if !exists && len(moving) > 0 {
		if left := s.stepWaitLeft(desired.Name); left > 0 {
			return StepGuard{
				InProgress: guard.InProgress,
				Hold: &upgrade.PhaseStatus{
					State: lifecyclev1alpha1.UpgradeInProgress,
					Message: fmt.Sprintf("Waiting for replicas to run outside the %d nodes that plan %s may take together (at most %s more): %s",
						concurrency, desired.Name, left.Round(time.Second), strings.Join(moving, "; ")),
				},
			}, nil
		}
	}

	// 2. Group.
	return guard, s.groupStep(ctx, scene, plan, risks, &guard)
}

// groupStep holds back from the plan one node of each Deployment at risk that is not protected otherwise, and lets go
// the nodes held before that are not needed any more (see GuardStep).
func (s *Spreader) groupStep(ctx context.Context, scene *stepScene, plan *upgradecattlev1.Plan, risks []stepRisk, guard *StepGuard) error {
	chosen := map[string]string{}
	var unprotected []string
	for i := range risks {
		risk := &risks[i]
		if slices.ContainsFunc(risk.nodes, func(name string) bool { return chosen[name] != "" }) {
			continue
		}
		candidates := slices.DeleteFunc(slices.Clone(risk.nodes), scene.applying)
		if len(candidates) == 0 {
			unprotected = append(unprotected, fmt.Sprintf(" All %d ready replicas of %s run on nodes being upgraded together (%s): none is kept ready.",
				len(risk.ready), risk.key, strings.Join(risk.nodes, ", ")))
			continue
		}
		pick := candidates[len(candidates)-1]
		if i := slices.IndexFunc(candidates, scene.isMine); i >= 0 {
			pick = candidates[i]
		}
		chosen[pick] = fmt.Sprintf(" Node %s is held back from this step of plan %s: all %d ready replicas of %s run on nodes %s, which the plan would take together.",
			pick, scene.name, len(risk.ready), risk.key, strings.Join(risk.nodes, ", "))
	}

	// Never leave the plan with nothing to take: when it upgrades no node and only held nodes are left, one is let go.
	if len(chosen) > 0 && len(plan.Status.Applying) == 0 &&
		!slices.ContainsFunc(scene.nodes, func(node corev1.Node) bool { return scene.inStep[node.Name] && chosen[node.Name] == "" }) {
		names := make([]string, 0, len(chosen))
		for name := range chosen {
			names = append(names, name)
		}
		slices.Sort(names)
		delete(chosen, names[0])
		guard.Note += fmt.Sprintf(" Node %s is taken although replicas of a Deployment run only on it and on nodes held back: no other node is left for plan %s.",
			names[0], scene.name)
	}

	if err := s.letGo(ctx, scene, chosen, guard); err != nil {
		return err
	}
	names := make([]string, 0, len(chosen))
	for name := range chosen {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := s.holdFromStep(ctx, findNode(scene.nodes, name), scene.name); err != nil {
			return err
		}
		guard.Note += chosen[name]
		guard.InProgress = true
	}
	for _, note := range unprotected {
		guard.Note += note
	}
	return nil
}

// stepRisks returns the Deployments at risk (see GuardStep), sorted by namespace and name.
func (s *Spreader) stepRisks(ctx context.Context, inStep map[string]bool, concurrency int64) ([]stepRisk, error) {
	deployments := &appsv1.DeploymentList{}
	if err := s.Client.List(ctx, deployments); err != nil {
		return nil, fmt.Errorf("listing the Deployments: %w", err)
	}
	pods := &corev1.PodList{}
	if err := s.podReader().List(ctx, pods); err != nil {
		return nil, fmt.Errorf("listing the pods: %w", err)
	}
	byNamespace := map[string][]corev1.Pod{}
	for i := range pods.Items {
		byNamespace[pods.Items[i].Namespace] = append(byNamespace[pods.Items[i].Namespace], pods.Items[i])
	}

	var risks []stepRisk
	for i := range deployments.Items {
		deployment := &deployments.Items[i]
		key := client.ObjectKeyFromObject(deployment)
		replicas := int32(1)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		if replicas < 2 || deployment.DeletionTimestamp != nil {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		if err != nil || selector.Empty() {
			continue
		}
		var own []corev1.Pod
		for _, pod := range byNamespace[deployment.Namespace] {
			if selector.Matches(labels.Set(pod.Labels)) {
				own = append(own, pod)
			}
		}
		ready, unsettled := classifyPods(own)

		var waiting string
		switch {
		case deployment.Status.ObservedGeneration < deployment.Generation ||
			deployment.Status.UpdatedReplicas != replicas || deployment.Status.Replicas != replicas:
			waiting = fmt.Sprintf("%s: rolling out", key)
		case unsettled > 0:
			waiting = fmt.Sprintf("%s: %d pod(s) starting or stopping", key, unsettled)
		}

		var onNodes []string
		for _, pod := range ready {
			onNodes = append(onNodes, pod.Spec.NodeName)
		}
		slices.Sort(onNodes)
		onNodes = slices.Compact(onNodes)

		if len(ready) < 2 {
			// A replica is starting (one that was just moved, or replaced after a drain) and the only ready one runs on
			// a node of the step: still at risk until the new one is ready. This does not depend on a move this process
			// remembers, so it also holds after the Lifecycle Manager itself was restarted.
			if waiting != "" && len(ready) == 1 && inStep[onNodes[0]] {
				risks = append(risks, stepRisk{key: key, spec: &deployment.Spec.Template.Spec, ready: ready, nodes: onNodes, waiting: waiting})
			}
			continue
		}
		if int64(len(onNodes)) > concurrency || slices.ContainsFunc(onNodes, func(name string) bool { return !inStep[name] }) {
			continue
		}
		risks = append(risks, stepRisk{key: key, spec: &deployment.Spec.Template.Spec, ready: ready, nodes: onNodes, waiting: waiting})
	}
	slices.SortFunc(risks, func(a, b stepRisk) int { return strings.Compare(a.key.String(), b.key.String()) })
	return risks, nil
}

// moveOutOfStep evicts the newest ready replica of a Deployment at risk when a node outside the step can run it, and
// returns a description and true while a move is under way or may be made later, false when the Deployment cannot be
// moved (it is then grouped).
func (s *Spreader) moveOutOfStep(ctx context.Context, planName string, risk *stepRisk, outside []corev1.Node) (string, bool) {
	moveKey := stepMoveKey{planName, risk.key}
	if risk.waiting != "" {
		return risk.waiting, true
	}
	if !anotherNodeFits(outside, "", risk.spec) {
		return "", false
	}
	where := fmt.Sprintf("%s: all %d ready replicas on nodes %s", risk.key, len(risk.ready), strings.Join(risk.nodes, ", "))
	if s.movedForStep(moveKey) {
		// The replacement of the move is ready on a node of the step: the scheduler does not place it outside.
		log.FromContext(ctx).Info("A replica moved off the nodes that an upgrade plan takes together came back to one of them; "+
			"a node is held back instead", "deployment", risk.key.String(), "nodes", risk.nodes)
		return "", false
	}

	newest := newestPod(risk.ready)
	eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: newest.Namespace, Name: newest.Name}}
	if err := s.Client.SubResource("eviction").Create(ctx, newest, eviction); err != nil {
		if !apierrors.IsNotFound(err) {
			// A PodDisruptionBudget that allows no disruption now answers 429.
			log.FromContext(ctx).Info("Could not evict a pod to move it out of the nodes upgraded together", "deployment", risk.key.String(),
				"pod", newest.Name, "error", err.Error())
		}
		return where, true
	}
	s.mu.Lock()
	s.stepMoves[moveKey]++
	s.mu.Unlock()
	// The replicas that stay are those to keep ready if the step is taken before the replacement is ready elsewhere.
	risk.ready = slices.DeleteFunc(risk.ready, func(pod *corev1.Pod) bool { return pod == newest })
	risk.nodes = risk.nodes[:0]
	for _, pod := range risk.ready {
		risk.nodes = append(risk.nodes, pod.Spec.NodeName)
	}
	slices.Sort(risk.nodes)
	risk.nodes = slices.Compact(risk.nodes)
	log.FromContext(ctx).Info("Moved one replica off the nodes that an upgrade plan takes together",
		"deployment", risk.key.String(), "pod", newest.Name, "node", newest.Spec.NodeName, "nodes", risk.nodes)
	return fmt.Sprintf("%s: moving pod %s off node %s", risk.key, newest.Name, newest.Spec.NodeName), true
}

// movedForStep: GuardStep has made stepMaxMoves moves for the Deployment and the plan while it stayed at risk. The
// moves of GuardStep are counted apart from those of Spread.
func (s *Spreader) movedForStep(key stepMoveKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initStepMaps()
	return s.stepMoves[key] >= stepMaxMoves
}

// forgetStepMoves forgets the moves made for the plan of the Deployments that are not at risk for it any more.
func (s *Spreader) forgetStepMoves(planName string, risks []stepRisk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initStepMaps()
	for key := range s.stepMoves {
		if key.plan == planName && !slices.ContainsFunc(risks, func(r stepRisk) bool { return r.key == key.deployment }) {
			delete(s.stepMoves, key)
		}
	}
}

func (s *Spreader) initStepMaps() {
	if s.stepMoves == nil {
		s.stepMoves = map[stepMoveKey]int{}
	}
	if s.holdSince == nil {
		s.holdSince = map[string]time.Time{}
	}
}

// stepWaitLeft returns how much longer the creation of the plan may be held for moves (0: not at all, or no more).
func (s *Spreader) stepWaitLeft(planName string) time.Duration {
	if s.Wait <= 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initStepMaps()
	key := "step/" + planName
	since, ok := s.holdSince[key]
	if !ok {
		since = s.now()
		s.holdSince[key] = since
	}
	return s.Wait - s.now().Sub(since)
}

func (s *Spreader) clearStepWait(planName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initStepMaps()
	delete(s.holdSince, "step/"+planName)
}

// letGo lets the plan take the nodes held for it that are not in keep.
func (s *Spreader) letGo(ctx context.Context, scene *stepScene, keep map[string]string, guard *StepGuard) error {
	for _, node := range scene.mine {
		if keep[node.Name] != "" {
			continue
		}
		patch := client.MergeFrom(node.DeepCopy())
		label := upgradeapi.LabelPlanName(scene.name)
		// L64: the label stays while the system-upgrade-controller move still holds the node (hold_owners.go).
		stillHeld := heldByAnotherOwner(node, scene.name, holdByStepGuard)
		if node.Labels[label] == planNodeDisabled && !stillHeld {
			delete(node.Labels, label)
		}
		node.Annotations[SpreadStepHoldAnnotation] = scene.name + stepReleased
		if err := s.Client.Patch(ctx, node, patch); err != nil {
			return fmt.Errorf("letting plan %q take node %q: %w", scene.name, node.Name, err)
		}
		log.FromContext(ctx).Info("A node held back from a step of the plan is let go", "plan", scene.name, "node", node.Name,
			"stillHeldBy", holdOwners(node, scene.name))
		guard.InProgress = true
	}
	return nil
}

// holdFromStep keeps the plan from taking the node until it is let go.
func (s *Spreader) holdFromStep(ctx context.Context, node *corev1.Node, planName string) error {
	label := upgradeapi.LabelPlanName(planName)
	if node.Labels[label] == planNodeDisabled && node.Annotations[SpreadStepHoldAnnotation] == planName {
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
	node.Annotations[SpreadStepHoldAnnotation] = planName
	if err := s.Client.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("holding node %q back from a step of plan %q: %w", node.Name, planName, err)
	}
	log.FromContext(ctx).Info("A node is held back from a step of the plan, so that a Deployment keeps a ready replica", "plan", planName, "node", node.Name)
	return nil
}

// forgetStepHold removes the mark of a node that was let go and has been upgraded (or is no longer the plan's).
func (s *Spreader) forgetStepHold(ctx context.Context, node *corev1.Node) error {
	patch := client.MergeFrom(node.DeepCopy())
	delete(node.Annotations, SpreadStepHoldAnnotation)
	if err := s.Client.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("updating node %q: %w", node.Name, err)
	}
	return nil
}

// apply returns the status of the plan with what the guard adds: a plan that the system-upgrade-controller calls
// complete while a node is held back or was let go and not upgraded yet is in progress, and the note is added to a
// plan that is not complete.
func (g StepGuard) apply(planName string, status *upgrade.PhaseStatus) *upgrade.PhaseStatus {
	if status == nil {
		return nil
	}
	if g.InProgress && status.State == lifecyclev1alpha1.PlanComplete {
		status = &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: fmt.Sprintf("Plan %s:", planName)}
	}
	if g.Note != "" && status.State != lifecyclev1alpha1.PlanComplete {
		status = &upgrade.PhaseStatus{State: status.State, Message: status.Message + g.Note}
	}
	return status
}
