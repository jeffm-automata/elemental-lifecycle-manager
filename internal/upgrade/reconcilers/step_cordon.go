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
	"strconv"
	"strings"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	planbuilder "github.com/suse/elemental-lifecycle-manager/internal/plan"
)

const (
	// StepCordonAnnotation on a node names the upgrade plan for which the Lifecycle Manager cordoned the node, together
	// with the other nodes that one step of the plan takes, before the first of them was drained. The value
	// "<plan>/released" says that the node was made schedulable again because the step did not take it (it was held
	// back, the plan gave up, or the plan did not take it in time); it is not cordoned again for that plan. Both are
	// removed once the plan has upgraded the node.
	StepCordonAnnotation = "lifecycle.suse.com/step-cordon"

	// StepCordonTimeAnnotation on a node holds the time at which the Lifecycle Manager cordoned it for a step.
	StepCordonTimeAnnotation = "lifecycle.suse.com/step-cordon-time"

	// DefaultStepCordonWait is how long a node cordoned for a step may wait for the plan to take it. After that it is
	// made schedulable again and left to the plan's own drain.
	DefaultStepCordonWait = 10 * time.Minute

	// staleStepCordonGrace is how long the mark of a plan that does not exist is kept: a plan is created right after
	// its nodes are cordoned, in the same pass.
	staleStepCordonGrace = 2 * time.Minute

	envCordonStep = "ELEMENTAL_CORDON_STEP"
)

// ParseCordonStep reads ELEMENTAL_CORDON_STEP (default true): whether the Lifecycle Manager cordons together the nodes
// that one step of an upgrade plan takes, before the first of them is drained. A value that is not a boolean keeps the
// default and is returned as an error.
func ParseCordonStep(getenv func(string) string) (bool, error) {
	v := strings.TrimSpace(getenv(envCordonStep))
	if v == "" {
		return true, nil
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		return true, fmt.Errorf("%s=%q: %w", envCordonStep, v, err)
	}
	return enabled, nil
}

// StepCordoner cordons together the nodes that one step of a plan takes, before the first of them is drained.
//
// The system-upgrade-controller starts one job per node of a step; each job cordons and drains its own node when its
// pod gets there. The nodes of one step are therefore cordoned one after the other, seconds apart (2 s in lab run
// L62, 3 + 2 with worker concurrency 2). A pod evicted from the first node in between can be placed by the scheduler
// on the second one, which is still schedulable. The drain of the second node lists its pods once, when it starts: a
// pod placed there just before is evicted, one placed after the list is not, and is stopped by the node's reboot
// without an eviction (cluster DNS, metrics-server and the snapshot controller in L62; DNS answered only part of its
// lookups for 48 s).
//
// So, for a plan that drains and takes more than one node at a time, the Lifecycle Manager cordons the nodes of the
// coming step itself, all in the same pass and before the plan is created (or before it takes them), and marks them
// with StepCordonAnnotation. A replica that is evicted from one of them (by a drain, or moved out by the step guard,
// Spreader.GuardStep) can then only start on a node outside the step.
//
// The step is known in advance when the nodes the plan has still to take, with those it upgrades now, are no more than
// its concurrency: the system-upgrade-controller then takes them all at once (that is the worker plan of a 3 + 2
// cluster with worker concurrency 2, and the last step of every plan). When more are left, the controller picks them
// in an order the Lifecycle Manager cannot know beforehand; the nodes it picked are cordoned as soon as the plan names
// them in status.applying. That is earlier than without this, but not certainly before the first drain.
//
// A node cordoned this way is never left cordoned by it:
//   - the job that upgrades the node makes it schedulable when it completes (the system-upgrade-controller does this
//     for every plan that cordons or drains), and the mark is then removed;
//   - a node that the step does not take after all (held back from the plan by the step guard, by the move of the
//     system-upgrade-controller or after a fallback, out of the plan's selector, or not taken within
//     DefaultStepCordonWait) and that the plan does not upgrade now is made schedulable again;
//   - marks of a plan that no longer exists (the phase ended, the plan was replaced or deleted with its Release) are
//     removed by ReleaseStaleStepCordons, and a node that the plan had not upgraded is made schedulable again.
//
// The marks are kept on the nodes, so a restart of the Lifecycle Manager in the middle of a step changes nothing. A
// node that was cordoned before (by an administrator, a drain of its own) is left as it is and not marked. A node that
// fell back from its trial boot is left to the fallback, which makes it schedulable once its job is gone. A plan that
// takes one node at a time is not changed. Errors are logged and never fail the upgrade.
type StepCordoner struct {
	// Client reads nodes and plans and patches nodes.
	Client client.Client
	// Wait is how long a cordoned node may wait for the plan to take it. Zero means DefaultStepCordonWait.
	Wait time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

func (c *StepCordoner) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// CordonStep cordons the nodes of the coming step of the given plan, makes schedulable again those it cordoned that
// the step does not take, and returns a note for the status of the plan. A nil StepCordoner does nothing.
func (c *StepCordoner) CordonStep(ctx context.Context, desired *upgradecattlev1.Plan) string {
	if c == nil || desired == nil {
		return ""
	}
	note, err := c.cordonStep(ctx, desired)
	if err != nil {
		log.FromContext(ctx).Info("Could not cordon the nodes of a step of the plan together; the upgrade goes on",
			"plan", desired.Name, "error", err.Error())
	}
	return note
}

func (c *StepCordoner) cordonStep(ctx context.Context, desired *upgradecattlev1.Plan) (string, error) {
	// The plan as it will be (its spec) and as the system-upgrade-controller sees it now (its status).
	view := desired.DeepCopy()
	existing := &upgradecattlev1.Plan{}
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("retrieving plan %q: %w", desired.Name, err)
		}
	} else {
		view.Status = existing.Status
		view.Annotations = existing.Annotations
	}

	nodes := &corev1.NodeList{}
	if err := c.Client.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("listing the nodes: %w", err)
	}
	selector, base, err := planSelectors(view)
	if err != nil {
		return "", err
	}
	scene := &controllerScene{plan: view, nodes: nodes.Items, selector: selector, base: base}
	step := stepToCordon(scene, desired)

	mine, released := desired.Name, desired.Name+stepReleased
	fallen := recordNodes(fallbackRecords(view))
	wait := c.Wait
	if wait <= 0 {
		wait = DefaultStepCordonWait
	}

	var cordoned []string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		value := node.Annotations[StepCordonAnnotation]
		switch {
		case value != mine && value != released:
			if !step[node.Name] || node.Spec.Unschedulable {
				continue
			}
			done, err := c.cordon(ctx, node, mine)
			if err != nil {
				return "", err
			}
			if done {
				cordoned = append(cordoned, node.Name)
			}
		case !base.Matches(labels.Set(node.Labels)) || scene.upgraded(node):
			// Upgraded (its job made it schedulable), or no longer the plan's.
			if err := c.forget(ctx, node); err != nil {
				return "", err
			}
		case value == released || scene.applying(node):
			// Let go before: stays so until upgraded. Upgraded now: its job makes it schedulable when it completes.
			if value == mine {
				cordoned = append(cordoned, node.Name)
			}
		case step[node.Name] && !timedOut(node, c.now(), wait):
			cordoned = append(cordoned, node.Name)
		default:
			// The step does not take it (held back, a fallback, the plan took others), or not in time.
			uncordon := !slices.Contains(fallen, node.Name)
			if uncordon {
				busy, err := applyingElsewhere(ctx, c.Client, node, desired.Namespace, desired.Name)
				if err != nil {
					return "", err
				}
				uncordon = !busy
			}
			if err := c.release(ctx, node, released, uncordon); err != nil {
				return "", err
			}
		}
	}

	if len(cordoned) < 2 {
		return "", nil
	}
	slices.Sort(cordoned)
	return fmt.Sprintf(" Nodes %s, which plan %s takes in one step, were cordoned together before the first of them was drained.",
		strings.Join(cordoned, ", "), desired.Name), nil
}

// stepToCordon returns the nodes of the coming step of the plan that are to be cordoned together: none for a plan that
// does not drain or takes one node at a time; otherwise the nodes it upgrades now and, when they and the nodes it has
// still to take are no more than its concurrency, those as well; none when that is a single node.
func stepToCordon(scene *controllerScene, desired *upgradecattlev1.Plan) map[string]bool {
	step := map[string]bool{}
	if desired.Spec.Concurrency < 2 || desired.Spec.Drain == nil {
		return step
	}
	label := upgradeapi.LabelPlanName(desired.Name)
	var applying, candidates []string
	for i := range scene.nodes {
		node := &scene.nodes[i]
		switch {
		case !scene.base.Matches(labels.Set(node.Labels)), scene.upgraded(node):
		case scene.applying(node):
			applying = append(applying, node.Name)
		case node.Labels[label] == planNodeDisabled, !scene.selects(node):
			// Held back from the plan (step guard, controller move, fallback), or not within its scope yet.
		default:
			candidates = append(candidates, node.Name)
		}
	}
	set := applying
	if int64(len(applying)+len(candidates)) <= desired.Spec.Concurrency {
		set = append(slices.Clone(applying), candidates...)
	}
	if len(set) < 2 {
		return step
	}
	for _, name := range set {
		step[name] = true
	}
	return step
}

// timedOut: the node was cordoned for the step longer ago than the wait (or at a time that cannot be read).
func timedOut(node *corev1.Node, now time.Time, wait time.Duration) bool {
	at, ok := annotationTime(node, StepCordonTimeAnnotation)
	return !ok || now.Sub(at) > wait
}

// cordon makes the node unschedulable and marks it. The patch carries the resourceVersion of the node as read, so it
// fails when the node changed meanwhile, e.g. when the job that upgraded it completed and made it schedulable: such
// a node is looked at again on the next pass. done is false when the patch was refused for that reason.
func (c *StepCordoner) cordon(ctx context.Context, node *corev1.Node, planName string) (bool, error) {
	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Spec.Unschedulable = true
	node.Annotations[StepCordonAnnotation] = planName
	node.Annotations[StepCordonTimeAnnotation] = c.now().UTC().Format(time.RFC3339)
	if err := c.Client.Patch(ctx, node, patch); err != nil {
		if apierrors.IsConflict(err) {
			log.FromContext(ctx).Info("A node changed while it was cordoned for a step; it is looked at again", "plan", planName, "node", node.Name)
			return false, nil
		}
		return false, fmt.Errorf("cordoning node %q for a step of plan %q: %w", node.Name, planName, err)
	}
	log.FromContext(ctx).Info("Cordoned a node together with the other nodes of a step of the plan, before the first is drained",
		"plan", planName, "node", node.Name)
	return true, nil
}

// release marks the node as let go and, when asked, makes it schedulable again.
func (c *StepCordoner) release(ctx context.Context, node *corev1.Node, value string, uncordon bool) error {
	patch := client.MergeFrom(node.DeepCopy())
	if uncordon {
		node.Spec.Unschedulable = false
	}
	node.Annotations[StepCordonAnnotation] = value
	delete(node.Annotations, StepCordonTimeAnnotation)
	if err := c.Client.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("making node %q schedulable again after a step: %w", node.Name, err)
	}
	log.FromContext(ctx).Info("A node cordoned for a step that the step does not take is let go", "node", node.Name, "uncordoned", uncordon)
	return nil
}

// forget removes the marks of the node and leaves its cordon as it is.
func (c *StepCordoner) forget(ctx context.Context, node *corev1.Node) error {
	return forgetStepCordon(ctx, c.Client, node, false)
}

func forgetStepCordon(ctx context.Context, c client.Client, node *corev1.Node, uncordon bool) error {
	patch := client.MergeFrom(node.DeepCopy())
	if uncordon {
		node.Spec.Unschedulable = false
	}
	delete(node.Annotations, StepCordonAnnotation)
	delete(node.Annotations, StepCordonTimeAnnotation)
	if err := c.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("removing the step cordon mark of node %q: %w", node.Name, err)
	}
	return nil
}

// applyingElsewhere: another plan that cordons or drains upgrades the node now; its cordon is not ours to undo.
func applyingElsewhere(ctx context.Context, c client.Client, node *corev1.Node, namespace, except string) (bool, error) {
	plans := &upgradecattlev1.PlanList{}
	if err := c.List(ctx, plans, client.InNamespace(namespace)); err != nil {
		return false, fmt.Errorf("listing the plans: %w", err)
	}
	hostname := node.Labels[corev1.LabelHostname]
	for i := range plans.Items {
		p := &plans.Items[i]
		if p.Name == except || (p.Spec.Drain == nil && !p.Spec.Cordon) {
			continue
		}
		if slices.Contains(p.Status.Applying, node.Name) || (hostname != "" && slices.Contains(p.Status.Applying, hostname)) {
			return true, nil
		}
	}
	return false, nil
}

// ReleaseStaleStepCordons removes the marks of StepCordoner that name a plan which does not exist any more (its phase
// ended, it was replaced by the plan of another version, or deleted with its Release), at least
// staleStepCordonGrace after the node was cordoned. A node that the Lifecycle Manager cordoned, that the plan had not
// upgraded (the plan's label on the node is missing or "disabled") and that no other plan upgrades now is made
// schedulable again. It is called with every reconcile of a Release, also of a deleted one.
func ReleaseStaleStepCordons(ctx context.Context, c client.Client, now time.Time) error {
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return fmt.Errorf("listing the nodes: %w", err)
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		value := node.Annotations[StepCordonAnnotation]
		if value == "" {
			continue
		}
		planName := strings.TrimSuffix(value, stepReleased)
		err := c.Get(ctx, client.ObjectKey{Namespace: planbuilder.Namespace, Name: planName}, &upgradecattlev1.Plan{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("retrieving plan %q: %w", planName, err)
		}
		if at, ok := annotationTime(node, StepCordonTimeAnnotation); ok && !at.IsZero() && now.Sub(at) < staleStepCordonGrace {
			continue
		}
		label := node.Labels[upgradeapi.LabelPlanName(planName)]
		uncordon := value == planName && node.Spec.Unschedulable && (label == "" || label == planNodeDisabled)
		if uncordon {
			busy, err := applyingElsewhere(ctx, c, node, planbuilder.Namespace, planName)
			if err != nil {
				return err
			}
			uncordon = !busy
		}
		if err := forgetStepCordon(ctx, c, node, uncordon); err != nil {
			return err
		}
		log.FromContext(ctx).Info("Removed the step cordon mark of a plan that is gone", "plan", planName, "node", node.Name, "uncordoned", uncordon)
	}
	return nil
}
