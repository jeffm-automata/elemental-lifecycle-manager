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
	"strings"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	planbuilder "github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// TrialFallbacksAnnotation on a SUC Plan records the nodes of the plan that fell back from the trial boot of
	// their new operating system (JSON, see FallbackRecord). The record outlives the pods that reported the fallback:
	// the job of such a node is removed, and with it its pods.
	TrialFallbacksAnnotation = "lifecycle.suse.com/trial-fallbacks"

	// TrialRetriedAtAnnotation on a SUC Plan holds the time of the last retry of fallen-back nodes on request. A
	// fallback reported by a pod that ended before it is the one that was retried, not a new one.
	TrialRetriedAtAnnotation = "lifecycle.suse.com/trial-retried-at"

	// TrialHeldNodesAnnotation on a SUC Plan names the nodes (comma-separated) that the Lifecycle Manager keeps from
	// being taken by the plan because another node of it fell back: they had not been upgraded and were not being
	// upgraded. They get the same label as a fallen-back node, and lose it with a retry on request.
	TrialHeldNodesAnnotation = "lifecycle.suse.com/trial-held-nodes"

	// planNodeDisabled is the value of the label upgradeapi.LabelPlanName(<plan>) on a node that the
	// system-upgrade-controller skips for that plan: it starts no job for the node and removes a running one.
	planNodeDisabled = "disabled"
)

// FallbackRecord is what a SUC Plan keeps about one node that fell back from its trial boot.
type FallbackRecord struct {
	// Node is the name of the node.
	Node string `json:"node"`
	// Message is the termination message of the upgrade step that found the node fallen back.
	Message string `json:"message"`
	// At is the time at which that step ended.
	At *metav1.Time `json:"at,omitempty"`
	// Uncordoned is set once the Lifecycle Manager has made the node schedulable again (or found it so). It is done
	// once: a node that somebody cordons afterwards stays cordoned.
	Uncordoned bool `json:"uncordoned,omitempty"`
}

// fallbackRecords reads the record of fallen-back nodes of a plan. A record that cannot be read is empty.
func fallbackRecords(plan *upgradecattlev1.Plan) []FallbackRecord {
	value := plan.Annotations[TrialFallbacksAnnotation]
	if value == "" {
		return nil
	}
	var records []FallbackRecord
	if err := json.Unmarshal([]byte(value), &records); err != nil {
		return nil
	}
	return records
}

// newFallbacks adds to the records the nodes that the attempts newly show fallen back. Fallbacks that ended before
// the last retry on request are the ones that were retried.
func newFallbacks(plan *upgradecattlev1.Plan, records []FallbackRecord, attempts []lifecyclev1alpha1.FailedAttempt) ([]FallbackRecord, bool) {
	retriedAt, _ := time.Parse(time.RFC3339, plan.Annotations[TrialRetriedAtAnnotation])
	changed := false
	for _, a := range trialFallbacks(attempts) {
		if !retriedAt.IsZero() && (a.At == nil || !a.At.After(retriedAt)) {
			continue
		}
		if slices.ContainsFunc(records, func(r FallbackRecord) bool { return r.Node == a.Node }) {
			continue
		}
		records = append(records, FallbackRecord{Node: a.Node, Message: a.Message, At: a.At})
		changed = true
	}
	slices.SortFunc(records, func(a, b FallbackRecord) int { return strings.Compare(a.Node, b.Node) })
	return records, changed
}

// staleFallbackAttempt reports whether an attempt is a fallback that ended before the last retry on request of the plan.
func staleFallbackAttempt(plan *upgradecattlev1.Plan, a lifecyclev1alpha1.FailedAttempt) bool {
	retriedAt, _ := time.Parse(time.RFC3339, plan.Annotations[TrialRetriedAtAnnotation])
	if retriedAt.IsZero() || a.ExitCode == nil || !planbuilder.IsTrialFallback(a.Container, *a.ExitCode, a.Message) {
		return false
	}
	return a.At == nil || !a.At.After(retriedAt)
}

func writeFallbackRecords(plan *upgradecattlev1.Plan, records []FallbackRecord) error {
	if len(records) == 0 {
		delete(plan.Annotations, TrialFallbacksAnnotation)
		return nil
	}
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	if plan.Annotations == nil {
		plan.Annotations = map[string]string{}
	}
	plan.Annotations[TrialFallbacksAnnotation] = string(data)
	return nil
}

// handleFallbacks keeps the nodes of a plan that fell back from their trial boot away from the upgrade: nothing
// cordons, drains or upgrades such a node again for this plan, unless somebody asks for a retry.
//
// For each fallen-back node:
//   - the node gets the label plan.upgrade.cattle.io/<plan>=disabled, the system-upgrade-controller's own way to skip a
//     node: it starts no job for it, and removes a running job of a node that it no longer applies the plan on. The
//     node selector of the plan is not changed, and neither is the plan's hash: the nodes done are not visited again;
//   - its job is removed at once, so that no further pod of it (backoffLimit 99) cordons and drains the node in the
//     time the system-upgrade-controller takes;
//   - with UncordonFallback, it is made schedulable again once no pod of the job runs on it any more: it runs the
//     operating system it ran before, which is healthy. Only once; a later cordon by somebody else is left alone.
//
// It returns the status of the phase (Failed with the nodes, or In progress after a retry on request) and whether the
// plan has fallen-back nodes at all; nil and false when it has none.
func (p *SUCPlanReconciler) handleFallbacks(ctx context.Context, plan *upgradecattlev1.Plan, failed []lifecyclev1alpha1.FailedAttempt, retryRequest string) (*upgrade.PhaseStatus, error) {
	records, changed := newFallbacks(plan, fallbackRecords(plan), failed)
	if len(records) == 0 {
		return nil, nil
	}

	// A retry on request: the request is new to the plan (a request that the plan was created with, or took before,
	// is not). Every fallen-back node of the plan is tried once more.
	if retryRequest != "" && plan.Annotations[planbuilder.RetryRequestAnnotation] != retryRequest {
		return p.retryFallbacks(ctx, plan, records, retryRequest)
	}

	if changed {
		patch := client.MergeFrom(plan.DeepCopy())
		if err := writeFallbackRecords(plan, records); err != nil {
			return nil, fmt.Errorf("recording the fallen-back nodes: %w", err)
		}
		if err := p.Patch(ctx, plan, patch); err != nil {
			return nil, fmt.Errorf("recording the fallen-back nodes: %w", err)
		}
		log.FromContext(ctx).Info("Nodes fell back from their trial boot: their upgrade jobs are stopped", "plan", plan.Name, "nodes", recordNodes(records))
	}

	// The upgrade stops here: the nodes of the plan that are not upgraded and not being upgraded are not taken
	// either. Without this the system-upgrade-controller would take the next node as soon as the fallen-back node's
	// job is gone, where before the job that kept refusing held the plan's only slot. A node that is being upgraded
	// is left to finish: removing its job could stop it in the middle of its upgrade.
	if err := p.holdRemainingNodes(ctx, plan, records); err != nil {
		return nil, err
	}

	uncordonedNow, waiting := []string{}, []string{}
	recordsChanged := false
	for i := range records {
		r := &records[i]
		if err := p.disableNode(ctx, plan.Name, r.Node); err != nil {
			return nil, err
		}
		if err := p.deleteNodeJobs(ctx, plan, r.Node); err != nil {
			return nil, err
		}
		if !p.UncordonFallback || r.Uncordoned {
			continue
		}
		done, uncordoned, err := p.uncordonWhenIdle(ctx, plan, r.Node)
		if err != nil {
			return nil, err
		}
		if !done {
			waiting = append(waiting, r.Node)
			continue
		}
		r.Uncordoned, recordsChanged = true, true
		if uncordoned {
			uncordonedNow = append(uncordonedNow, r.Node)
		}
	}
	if recordsChanged {
		patch := client.MergeFrom(plan.DeepCopy())
		if err := writeFallbackRecords(plan, records); err != nil {
			return nil, err
		}
		if err := p.Patch(ctx, plan, patch); err != nil {
			return nil, fmt.Errorf("recording the uncordon of fallen-back nodes: %w", err)
		}
	}
	if len(uncordonedNow) > 0 {
		log.FromContext(ctx).Info("Made fallen-back nodes schedulable again", "plan", plan.Name, "nodes", uncordonedNow)
	}

	status := &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeFailed, Message: describeFallbackRecords(plan.Name, records)}
	note, err := p.describeFallenBackNodes(ctx, records, waiting)
	if err != nil {
		return nil, err
	}
	status.Message += note
	return status, nil
}

// retryFallbacks starts the upgrade of the fallen-back nodes of a plan again, on request: each node gets the request
// in its annotation planbuilder.TrialRetryAnnotation (which lets its upgrade step upgrade it once more instead of
// refusing), the label that keeps the system-upgrade-controller away is removed, and the record is cleared. The
// Release forgets the fallbacks of these nodes (AttemptLog.RecordRetry).
func (p *SUCPlanReconciler) retryFallbacks(ctx context.Context, plan *upgradecattlev1.Plan, records []FallbackRecord, request string) (*upgrade.PhaseStatus, error) {
	nodes := recordNodes(records)
	for _, name := range nodes {
		node := &corev1.Node{}
		if err := p.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("reading node %q: %w", name, err)
		}
		patch := client.MergeFrom(node.DeepCopy())
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[planbuilder.TrialRetryAnnotation] = request
		if node.Labels[upgradeapi.LabelPlanName(plan.Name)] == planNodeDisabled {
			delete(node.Labels, upgradeapi.LabelPlanName(plan.Name))
		}
		if err := p.Patch(ctx, node, patch); err != nil {
			return nil, fmt.Errorf("asking node %q to try its upgrade again: %w", name, err)
		}
	}

	// The nodes that were held because of the fallback may be taken again as well.
	for _, name := range heldNodes(plan) {
		if err := p.enableNode(ctx, plan.Name, name); err != nil {
			return nil, err
		}
	}

	patch := client.MergeFrom(plan.DeepCopy())
	if plan.Annotations == nil {
		plan.Annotations = map[string]string{}
	}
	delete(plan.Annotations, TrialHeldNodesAnnotation)
	plan.Annotations[planbuilder.RetryRequestAnnotation] = request
	plan.Annotations[TrialRetriedAtAnnotation] = p.Now().UTC().Format(time.RFC3339)
	delete(plan.Annotations, TrialFallbacksAnnotation)
	delete(plan.Annotations, PlanRetriesAnnotation)
	delete(plan.Annotations, PlanRetryRequestedAtAnnotation)
	if err := p.Patch(ctx, plan, patch); err != nil {
		return nil, fmt.Errorf("clearing the record of fallen-back nodes: %w", err)
	}

	if p.Attempts != nil {
		for _, name := range nodes {
			p.Attempts.RecordRetry(plan.Name, name)
		}
	}
	log.FromContext(ctx).Info("Trying the upgrade of fallen-back nodes again, on request", "plan", plan.Name, "nodes", nodes, "request", request)

	return &upgrade.PhaseStatus{
		State: lifecyclev1alpha1.UpgradeInProgress,
		Message: fmt.Sprintf("Plan %s: the upgrade of node %s, which fell back from its trial boot, is tried again on request (%s), with a new trial boot",
			plan.Name, strings.Join(nodes, ", "), request),
	}, nil
}

// disableNode gives a node the label with which the system-upgrade-controller skips it for the plan.
func (p *SUCPlanReconciler) disableNode(ctx context.Context, planName, name string) error {
	node := &corev1.Node{}
	if err := p.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		return client.IgnoreNotFound(err)
	}
	label := upgradeapi.LabelPlanName(planName)
	if node.Labels[label] == planNodeDisabled {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	node.Labels[label] = planNodeDisabled
	if err := p.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("keeping plan %q away from node %q: %w", planName, name, err)
	}
	return nil
}

// enableNode removes the label with which the system-upgrade-controller skips a node for the plan, if it is that.
func (p *SUCPlanReconciler) enableNode(ctx context.Context, planName, name string) error {
	node := &corev1.Node{}
	if err := p.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		return client.IgnoreNotFound(err)
	}
	label := upgradeapi.LabelPlanName(planName)
	if node.Labels[label] != planNodeDisabled {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	delete(node.Labels, label)
	if err := p.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("letting plan %q take node %q again: %w", planName, name, err)
	}
	return nil
}

func heldNodes(plan *upgradecattlev1.Plan) []string {
	value := strings.TrimSpace(plan.Annotations[TrialHeldNodesAnnotation])
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

// holdRemainingNodes keeps the plan from taking the nodes it selects that are not upgraded by it (no label with the
// plan's hash), are not being upgraded (not in status.applying) and did not fall back: they get the label with which
// the system-upgrade-controller skips them, and are named on the plan so that a retry on request lets them go again.
func (p *SUCPlanReconciler) holdRemainingNodes(ctx context.Context, plan *upgradecattlev1.Plan, records []FallbackRecord) error {
	if plan.Spec.NodeSelector == nil {
		return nil
	}
	nodes, err := p.listNodesForPlan(ctx, plan)
	if err != nil {
		return fmt.Errorf("listing the nodes of plan %q: %w", plan.Name, err)
	}
	label := upgradeapi.LabelPlanName(plan.Name)
	held := heldNodes(plan)
	added := false
	for i := range nodes.Items {
		node := &nodes.Items[i]
		hostname := node.Labels[corev1.LabelHostname]
		switch {
		case slices.ContainsFunc(records, func(r FallbackRecord) bool { return r.Node == node.Name }):
		case slices.Contains(plan.Status.Applying, node.Name) || (hostname != "" && slices.Contains(plan.Status.Applying, hostname)):
		case node.Labels[label] != "" && node.Labels[label] != planNodeDisabled:
			// Upgraded by the plan (the label holds its hash).
		case slices.Contains(held, node.Name):
			if err := p.disableNode(ctx, plan.Name, node.Name); err != nil {
				return err
			}
		case node.Labels[label] == planNodeDisabled:
			// Kept away by somebody else; not ours to let go on a retry.
		default:
			if err := p.disableNode(ctx, plan.Name, node.Name); err != nil {
				return err
			}
			held = append(held, node.Name)
			added = true
		}
	}
	if !added {
		return nil
	}
	slices.Sort(held)
	patch := client.MergeFrom(plan.DeepCopy())
	if plan.Annotations == nil {
		plan.Annotations = map[string]string{}
	}
	plan.Annotations[TrialHeldNodesAnnotation] = strings.Join(held, ",")
	if err := p.Patch(ctx, plan, patch); err != nil {
		return fmt.Errorf("recording the nodes held by plan %q: %w", plan.Name, err)
	}
	log.FromContext(ctx).Info("Nodes not upgraded yet are not taken by the plan after a fallback", "plan", plan.Name, "nodes", held)
	return nil
}

// deleteNodeJobs removes the jobs of the plan for a node, with their pods.
func (p *SUCPlanReconciler) deleteNodeJobs(ctx context.Context, plan *upgradecattlev1.Plan, node string) error {
	jobs := &batchv1.JobList{}
	if err := p.List(ctx, jobs, client.InNamespace(plan.Namespace), client.MatchingLabels{upgradeapi.LabelPlan: plan.Name, upgradeapi.LabelNode: node}); err != nil {
		return fmt.Errorf("listing the jobs of node %q: %w", node, err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.DeletionTimestamp != nil {
			continue
		}
		if err := p.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("removing job %q of node %q: %w", job.Name, node, err)
		}
		log.FromContext(ctx).Info("Removed the upgrade job of a node that fell back from its trial boot", "job", job.Name, "node", node)
	}
	return nil
}

// uncordonWhenIdle makes a node schedulable once no pod of the plan runs on it. done says that nothing is left to do
// for the node (it was uncordoned now, was schedulable already, or is gone); uncordoned that it was uncordoned now.
func (p *SUCPlanReconciler) uncordonWhenIdle(ctx context.Context, plan *upgradecattlev1.Plan, name string) (done, uncordoned bool, err error) {
	reader := p.PodReader
	if reader == nil {
		reader = p.Client
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(plan.Namespace), client.MatchingLabels{upgradeapi.LabelPlan: plan.Name}); err != nil {
		return false, false, fmt.Errorf("listing pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == name && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			// A pod of the job is still there (it is being removed): its drain could cordon the node again.
			return false, false, nil
		}
	}

	node := &corev1.Node{}
	if err := p.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return true, false, nil
		}
		return false, false, fmt.Errorf("reading node %q: %w", name, err)
	}
	if !node.Spec.Unschedulable {
		return true, false, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.Unschedulable = false
	if err := p.Patch(ctx, node, patch); err != nil {
		return false, false, fmt.Errorf("making node %q schedulable again: %w", name, err)
	}
	return true, true, nil
}

// describeFallenBackNodes says in which state the fallen-back nodes are: cordoned, schedulable again, or waiting for
// the pods of their removed job to go before they are made schedulable.
func (p *SUCPlanReconciler) describeFallenBackNodes(ctx context.Context, records []FallbackRecord, waiting []string) (string, error) {
	nodes := &corev1.NodeList{}
	if err := p.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("listing nodes: %w", err)
	}
	var cordoned, schedulable, gone []string
	for _, r := range records {
		i := slices.IndexFunc(nodes.Items, func(n corev1.Node) bool { return n.Name == r.Node })
		switch {
		case i < 0:
			gone = append(gone, r.Node)
		case slices.Contains(waiting, r.Node):
		case nodes.Items[i].Spec.Unschedulable:
			cordoned = append(cordoned, r.Node)
		default:
			schedulable = append(schedulable, r.Node)
		}
	}

	note := ". Its upgrade job is stopped: nothing cordons, drains or upgrades it again for this release unless a retry is requested"
	if len(schedulable) > 0 {
		note += ". Schedulable again: " + strings.Join(schedulable, ", ")
	}
	if len(waiting) > 0 {
		note += ". Made schedulable once the pods of its stopped job are gone: " + strings.Join(waiting, ", ")
	}
	if len(cordoned) > 0 {
		note += ". Still cordoned: " + strings.Join(cordoned, ", ")
	}
	if len(gone) > 0 {
		note += ". No longer part of the cluster: " + strings.Join(gone, ", ")
	}
	return note, nil
}

func recordNodes(records []FallbackRecord) []string {
	nodes := make([]string, 0, len(records))
	for _, r := range records {
		nodes = append(nodes, r.Node)
	}
	return nodes
}

// describeFallbackRecords says which nodes fell back from their trial boot and that the upgrade stops there.
func describeFallbackRecords(planName string, records []FallbackRecord) string {
	return fmt.Sprintf("Plan %s: node %s fell back from the trial boot of the new operating system to the snapshot it ran before (%s). "+
		"The upgrade stops here and is not retried by itself: the node runs its previous operating system and the nodes that are not "+
		"upgraded yet are left as they are",
		planName, strings.Join(recordNodes(records), ", "), strings.TrimSpace(strings.TrimPrefix(records[0].Message, planbuilder.TrialFallbackPrefix)))
}
