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
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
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

// planReasonJobFailed is the reason that SUC sets on the 'Complete' condition
// of a Plan when one of the jobs applying it has failed.
const planReasonJobFailed = "JobFailed"

const (
	// MaxPlanRetries is the number of times that a SUC Plan with a failed job is retried before it is given up.
	MaxPlanRetries = 3

	// PlanRetriesAnnotation holds the number of times that a SUC Plan has been retried after a failed job.
	// Removing the annotation from a Plan that has been given up makes it eligible for retries again.
	PlanRetriesAnnotation = "lifecycle.suse.com/retries"

	// PlanRetryRequestedAtAnnotation holds the time at which the last retry of a SUC Plan was requested.
	PlanRetryRequestedAtAnnotation = "lifecycle.suse.com/retry-requested-at"

	// planRetryGracePeriod is the time that SUC is given to start a job for a retry that has been requested.
	planRetryGracePeriod = 2 * time.Minute
)

// PlanResult provides information about the current status of the SUC Plan as seen
// in the upgrade process and the nodes that this plan relates to.
type PlanResult struct {
	Status *upgrade.PhaseStatus
	Nodes  []corev1.Node
}

// PlanReconciler ensures that a specific SUC Plan reflects the desired release state.
type PlanReconciler interface {
	Reconcile(ctx context.Context, desired *upgradecattlev1.Plan) (*PlanResult, error)
}

type SUCPlanReconciler struct {
	client.Client

	// Now returns the current time.
	Now func() time.Time

	// PodReader lists the pods of the jobs. Nil means the client.
	PodReader client.Reader
	// Attempts takes the attempts of jobs that ended without success. Nil: they are not looked for.
	Attempts *AttemptLog
	// MoveUpgradeController moves the system-upgrade-controller off a node, through the eviction API, before an OS
	// plan takes that node (see guardUpgradeController). False leaves it to be stopped by the node's reboot.
	MoveUpgradeController bool
	// UncordonFallback makes a node that fell back from its trial boot schedulable again once its upgrade job is
	// stopped: it runs the operating system it ran before. False leaves it cordoned (the system-upgrade-controller
	// makes a node schedulable only when its job succeeds).
	UncordonFallback bool
}

// AttemptLog hands the failed attempts that the plan reconciler sees to whoever writes the status of the Release.
type AttemptLog struct {
	mu       sync.Mutex
	attempts []lifecyclev1alpha1.FailedAttempt
	retried  []NodePlan
}

// NodePlan names a node of a plan.
type NodePlan struct {
	Plan, Node string
}

// RecordRetry notes that the upgrade of a node that fell back from its trial boot is tried again on request, so that
// the Release forgets that fallback.
func (l *AttemptLog) RecordRetry(plan, node string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.retried = append(l.retried, NodePlan{Plan: plan, Node: node})
}

// DrainRetries returns the retries recorded since the last call and forgets them.
func (l *AttemptLog) DrainRetries() []NodePlan {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.retried
	l.retried = nil
	return out
}

// Record adds attempts to the log.
func (l *AttemptLog) Record(attempts ...lifecyclev1alpha1.FailedAttempt) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attempts = append(l.attempts, attempts...)
}

// Drain returns the attempts recorded since the last call and forgets them.
func (l *AttemptLog) Drain() []lifecyclev1alpha1.FailedAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.attempts
	l.attempts = nil
	return out
}

// attemptMessageLimit is the length to which the message of a failed attempt is shortened.
const attemptMessageLimit = 300

func NewSUCPlanReconciler(c client.Client) *SUCPlanReconciler {
	return &SUCPlanReconciler{Client: c, Now: time.Now}
}

// Reconcile attempts to retrieve the desired SUC plan, or create it if it is missing.
// It then provides a report on for the plan as seen in the upgrade process.
func (p *SUCPlanReconciler) Reconcile(ctx context.Context, desired *upgradecattlev1.Plan) (*PlanResult, error) {
	// The node that the system-upgrade-controller runs on is held before the plan exists, so that the controller does
	// not take it first, and the controller is moved off it before it is upgraded.
	var guard controllerGuard
	if p.MoveUpgradeController && rebootsNodes(desired.Name) {
		existing := &upgradecattlev1.Plan{}
		err := p.Get(ctx, client.ObjectKeyFromObject(desired), existing)
		switch {
		case err == nil && len(fallbackRecords(existing)) > 0:
			// L68: a node of the plan fell back from its trial boot, so the upgrade stops here. The node of the controller
			// stays held as it is: moving the controller and letting its node go would let the plan take that node
			// (seen in the lab: the held control plane node was cordoned and upgraded after the fallback). The move
			// goes on once a retry on request has cleared the record.
		case err == nil:
			guard = p.guardUpgradeController(ctx, existing, true)
		case apierrors.IsNotFound(err):
			guard = p.guardUpgradeController(ctx, desired, false)
		default:
			return nil, fmt.Errorf("parsing plan: %w", err)
		}
	}

	plan, err := p.getOrCreatePlan(ctx, desired)
	if err != nil {
		return nil, fmt.Errorf("parsing plan: %w", err)
	}

	result := &PlanResult{Status: parsePhaseStatusFromPlan(plan)}
	if guard.inProgress && result.Status.State == lifecyclev1alpha1.PlanComplete {
		// The controller has nothing left to take only because a node is held for the move, or was let go a moment
		// ago: the plan is not done.
		result.Status = &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: fmt.Sprintf("Plan %s:", plan.Name)}
	}
	if guard.note != "" && result.Status.State != lifecyclev1alpha1.PlanComplete {
		result.Status.Message += guard.note
	}

	// Attempts that ended without success while the job goes on: a job of a plan is tried again many times before
	// the system upgrade controller reports it as failed, so without this nothing says that anything went wrong
	// (a node that lost power during its upgrade; a drain that failed right after a reboot). The pods are gone
	// when the plan is removed at the end of its phase, so they are looked at while they are there.
	var failed []lifecyclev1alpha1.FailedAttempt
	if p.Attempts != nil {
		var err error
		failed, err = p.failedAttempts(ctx, plan)
		if err != nil {
			// What is reported about attempts never holds up the upgrade.
			log.FromContext(ctx).Info("The pods of the plan could not be read", "plan", plan.Name, "error", err.Error())
		}
		// A fallback that a pod reported before the last retry on request is the one that was retried.
		failed = slices.DeleteFunc(failed, func(a lifecyclev1alpha1.FailedAttempt) bool { return staleFallbackAttempt(plan, a) })
		p.Attempts.Record(failed...)
		if result.Status.State == lifecyclev1alpha1.UpgradeInProgress {
			result.Status.Message += describeAttempts(failed, plan.Status.Applying)
		}
	}

	// A node that fell back from the trial boot of its new operating system stops the upgrade: the plan is not
	// retried, the phase fails with the node, and no later plan or phase starts. The node runs the system it ran
	// before; its job is stopped and nothing cordons, drains or upgrades it again for this plan, unless a retry is
	// requested. The record is kept on the plan, so this holds after the pods that reported it are gone.
	fallbackStatus, err := p.handleFallbacks(ctx, plan, failed, desired.Annotations[planbuilder.RetryRequestAnnotation])
	if err != nil {
		return nil, fmt.Errorf("handling nodes of plan %q that fell back from their trial boot: %w", plan.Name, err)
	}
	if fallbackStatus != nil {
		result.Status = fallbackStatus
		return result, nil
	}

	switch result.Status.State {
	case lifecyclev1alpha1.PlanComplete:
		if err := p.forgetRetries(ctx, plan); err != nil {
			return nil, fmt.Errorf("resetting retries of plan %q: %w", plan.Name, err)
		}

		nodes, err := p.listNodesForPlan(ctx, plan)
		if err != nil {
			return nil, fmt.Errorf("listing plan %q nodes: %w", plan.Name, err)
		}
		result.Nodes = nodes.Items
	case lifecyclev1alpha1.UpgradeFailed:
		// SUC cordons a node before the upgrade and only makes it schedulable again when the job succeeds,
		// so the nodes of a failed job stay cordoned. Say so, as nothing else on the cluster does.
		note, err := p.describeFailedNodes(ctx, plan)
		if err != nil {
			return nil, fmt.Errorf("inspecting nodes of failed plan %q: %w", plan.Name, err)
		}
		result.Status.Message += note

		if err := p.retryFailedPlan(ctx, plan, result.Status, desired.Annotations[planbuilder.RetryRequestAnnotation]); err != nil {
			return nil, fmt.Errorf("retrying failed plan %q: %w", plan.Name, err)
		}
	}

	return result, nil
}

// getOrCreatePlan attempts to retrieve a SUC Plan, or create it if it is missing.
func (p *SUCPlanReconciler) getOrCreatePlan(ctx context.Context, desired *upgradecattlev1.Plan) (plan *upgradecattlev1.Plan, err error) {
	logger := log.FromContext(ctx)

	plan = &upgradecattlev1.Plan{}
	err = p.Get(ctx, types.NamespacedName{
		Name:      desired.Name,
		Namespace: desired.Namespace,
	}, plan)

	if apierrors.IsNotFound(err) {
		logger.Info("Creating SUC Plan", "name", desired.Name)
		if err = p.Create(ctx, desired); err != nil {
			return nil, err
		}
		return desired, nil
	}

	if err != nil {
		return nil, err
	}

	return plan, nil
}

// listNodesForPlan lists the nodes that the specified SUC Plan is responsible for.
func (p *SUCPlanReconciler) listNodesForPlan(ctx context.Context, plan *upgradecattlev1.Plan) (nodes *corev1.NodeList, err error) {
	selector, err := metav1.LabelSelectorAsSelector(plan.Spec.NodeSelector)
	if err != nil {
		return nil, fmt.Errorf("parsing node selector: %w", err)
	}

	nodes = &corev1.NodeList{}
	if err := p.List(ctx, nodes, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("listing nodes with selector %s: %w", selector, err)
	}

	return nodes, nil
}

// retryFailedPlan decides what happens to a SUC Plan with a failed job and updates the given status of the Plan accordingly.
//
// SUC does not start another job for the node of a failed job by itself: it only looks at a Plan again when the Plan
// changes. A retry is therefore requested by changing an annotation of the Plan, which also counts the retries. SUC keeps
// a failed job for some time before it removes it, and a new job cannot be created while the failed one exists,
// so the retry is requested once the failed job is gone. That leaves time to inspect the job and its pods.
//
// A Plan is retried MaxPlanRetries times. A job that failed for a passing reason, e.g. a node that took too long to reboot,
// succeeds on a retry. A job that keeps failing needs a person, and retrying it for ever would only hide that.
//
// A Plan that was given up is retried in full again when the Release carries a retry request that the Plan has
// not seen (retryRequest, see lifecyclev1alpha1.RetryRequestedAnnotation): somebody has looked at the failure.
func (p *SUCPlanReconciler) retryFailedPlan(ctx context.Context, plan *upgradecattlev1.Plan, status *upgrade.PhaseStatus, retryRequest string) error {
	jobs := &batchv1.JobList{}
	if err := p.List(ctx, jobs, client.InNamespace(plan.Namespace), client.MatchingLabels{upgradeapi.LabelPlan: plan.Name}); err != nil {
		return fmt.Errorf("listing jobs: %w", err)
	}

	var failedJobs, otherJobs int
	for i := range jobs.Items {
		if isJobFailed(&jobs.Items[i]) {
			failedJobs++
		} else {
			otherJobs++
		}
	}

	retries, _ := strconv.Atoi(plan.Annotations[PlanRetriesAnnotation])
	requestedAt, _ := time.Parse(time.RFC3339, plan.Annotations[PlanRetryRequestedAtAnnotation])
	requested := !requestedAt.IsZero() && p.Now().Sub(requestedAt) < planRetryGracePeriod

	switch {
	case otherJobs > 0 || (failedJobs == 0 && requested):
		// SUC only updates the Plan when the job of the retry finishes, until then the Plan shows the previous failure.
		status.State = lifecyclev1alpha1.UpgradeInProgress
		status.Message = fmt.Sprintf("Retry %d of %d in progress after: %s", retries, MaxPlanRetries, status.Message)
	case retries >= MaxPlanRetries && retryRequest != "" && plan.Annotations[planbuilder.RetryRequestAnnotation] != retryRequest:
		patch := client.MergeFrom(plan.DeepCopy())
		plan.Annotations[planbuilder.RetryRequestAnnotation] = retryRequest
		delete(plan.Annotations, PlanRetriesAnnotation)
		delete(plan.Annotations, PlanRetryRequestedAtAnnotation)
		if err := p.Patch(ctx, plan, patch); err != nil {
			return fmt.Errorf("starting the retries again: %w", err)
		}

		log.FromContext(ctx).Info("Retrying a SUC Plan that was given up, on request", "name", plan.Name, "request", retryRequest)

		status.State = lifecyclev1alpha1.UpgradeInProgress
		status.Message = fmt.Sprintf("Retries started again on request (%s) after: %s", retryRequest, status.Message)
	case retries >= MaxPlanRetries:
		status.Message += fmt.Sprintf(". Giving up after %d retries", MaxPlanRetries)
	case failedJobs > 0:
		status.Message += fmt.Sprintf(". Retry %d of %d follows once the failed job has been removed", retries+1, MaxPlanRetries)
	default:
		retries++

		patch := client.MergeFrom(plan.DeepCopy())
		if plan.Annotations == nil {
			plan.Annotations = map[string]string{}
		}
		plan.Annotations[PlanRetriesAnnotation] = strconv.Itoa(retries)
		plan.Annotations[PlanRetryRequestedAtAnnotation] = p.Now().UTC().Format(time.RFC3339)
		if err := p.Patch(ctx, plan, patch); err != nil {
			return fmt.Errorf("requesting retry: %w", err)
		}

		log.FromContext(ctx).Info("Retrying SUC Plan after a failed job", "name", plan.Name, "retry", retries, "failure", status.Message)

		status.State = lifecyclev1alpha1.UpgradeInProgress
		status.Message = fmt.Sprintf("Retry %d of %d in progress after: %s", retries, MaxPlanRetries, status.Message)
	}

	return nil
}

// forgetRetries removes the record of the retries from a SUC Plan that has completed,
// so that a failure on a node that joins the cluster later is retried in full again.
func (p *SUCPlanReconciler) forgetRetries(ctx context.Context, plan *upgradecattlev1.Plan) error {
	_, retried := plan.Annotations[PlanRetriesAnnotation]
	_, requested := plan.Annotations[PlanRetryRequestedAtAnnotation]
	if !retried && !requested {
		return nil
	}

	patch := client.MergeFrom(plan.DeepCopy())
	delete(plan.Annotations, PlanRetriesAnnotation)
	delete(plan.Annotations, PlanRetryRequestedAtAnnotation)

	return p.Patch(ctx, plan, patch)
}

// isJobFailed returns true if the given job has failed.
func isJobFailed(job *batchv1.Job) bool {
	for _, cond := range job.Status.Conditions {
		if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// rebootOutcomeAfter is the time after which a pod that follows an interrupted one tells what the interruption was:
// on a node that was rebooted into the new system the upgrade step ends within seconds ("already at correct
// version"); a step that is still running after this time is doing the upgrade again.
const rebootOutcomeAfter = 90 * time.Second

// upgradeContainer is the container of a job of a plan that installs the release on the node and reboots it.
const upgradeContainer = "upgrade"

// failedAttempts returns one entry for every container of a pod of the plan that ended with an error, and one for
// every pod that failed without any container saying why (its node went away).
//
// Not every such pod is an attempt that failed. The upgrade step ends by rebooting its node, and the kubelet that
// comes back reports the container it lost exactly as it reports one lost to a power cut: exit code 255, reason
// "Unknown" (or 143, "Error", when the shutdown reached the container first). First lab run with this report: six
// entries after an upgrade with one power cut, one of them the cut and five the nodes' own reboots; a healthy
// upgrade of five nodes listed five. The exit code does not tell the two apart; what follows on the node does:
//
//   - the next pod of the job on that node succeeds: the node came back on the new system, the interruption was
//     the reboot of the upgrade. Not an attempt that failed, never listed;
//   - the node is interrupted again, or the upgrade step of the next pod runs longer than rebootOutcomeAfter: the
//     node came back on the system it ran before and the upgrade is done again. The interruption was a failure;
//   - nothing has followed yet: not known, and not listed until it is.
//
// A step that ends by itself with an error (exit code 1: the script says why), and every other container (drain,
// cordon, prepare), is listed at once, as before.
func (p *SUCPlanReconciler) failedAttempts(ctx context.Context, plan *upgradecattlev1.Plan) ([]lifecyclev1alpha1.FailedAttempt, error) {
	reader := p.PodReader
	if reader == nil {
		reader = p.Client
	}

	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(plan.Namespace), client.MatchingLabels{upgradeapi.LabelPlan: plan.Name}); err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}

	byNode := map[string][]*corev1.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		byNode[pod.Spec.NodeName] = append(byNode[pod.Spec.NodeName], pod)
	}

	now := p.Now()
	stopped := stoppedNodes(plan)
	var out []lifecyclev1alpha1.FailedAttempt
	for _, node := range slices.Sorted(maps.Keys(byNode)) {
		nodePods := byNode[node]
		slices.SortStableFunc(nodePods, func(a, b *corev1.Pod) int {
			if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
				return c
			}
			return strings.Compare(a.Name, b.Name)
		})

		for i, pod := range nodePods {
			attempts, interrupted := podAttempts(pod, plan.Name)
			if interrupted {
				switch interruptionOutcome(nodePods[i+1:], now, !planbuilder.HasTrial(plan)) {
				case interruptionWasReboot, interruptionNotKnown:
					// Only the entries of the upgrade step are held back: another container of the same pod that
					// ended with an error is an attempt that failed whatever happened to the step after it.
					attempts = slices.DeleteFunc(attempts, func(a lifecyclev1alpha1.FailedAttempt) bool {
						return a.Container == upgradeContainer || a.Container == ""
					})
				}
			}
			if since, ok := stopped[node]; ok {
				attempts = slices.DeleteFunc(attempts, func(a lifecyclev1alpha1.FailedAttempt) bool {
					return killedByStop(pod, a, since)
				})
			}
			out = append(out, attempts...)
		}
	}

	seen := metav1.NewTime(now.UTC().Truncate(time.Second))
	for i := range out {
		if out[i].At == nil {
			out[i].At = &seen
		}
	}

	return out, nil
}

// stoppedNodes returns, for each node whose job the Lifecycle Manager stops because the node fell back from its trial
// boot (the plan's fallback record), the time of that fallback. The record goes with a retry on request.
func stoppedNodes(plan *upgradecattlev1.Plan) map[string]time.Time {
	out := map[string]time.Time{}
	for _, r := range fallbackRecords(plan) {
		if r.At != nil {
			out[r.Node] = r.At.Time
		}
	}
	return out
}

// killedByStop reports whether an entry of a pod on a stopped node is the stop itself, not an attempt: the Lifecycle
// Manager (or the system-upgrade-controller, for the node it no longer applies the plan on) removes the node's job
// after the fallback, and a container of a pod that was still running then ends killed (exit code 137 or 143), or the
// pod being removed fails as a whole. L56: "container drain ... ended with exit code 143" was listed as a second
// failed attempt after the refusal. Only what ended after the fallback counts as the stop; a refusal of the fallback
// (exit code planbuilder.TrialFallbackExitCode) and any other error stay attempts.
func killedByStop(pod *corev1.Pod, a lifecyclev1alpha1.FailedAttempt, fallbackAt time.Time) bool {
	ended := a.At
	if ended == nil {
		ended = pod.DeletionTimestamp
	}
	if ended == nil || ended.Time.Before(fallbackAt) {
		return false
	}
	if a.Container == "" {
		return pod.DeletionTimestamp != nil
	}
	return a.ExitCode != nil && (*a.ExitCode == 137 || *a.ExitCode == 143)
}

// podAttempts returns the containers of the pod that ended with an error, or the pod itself when it failed without
// a container saying why. interrupted says that the upgrade step did not end by itself: the kubelet lost the
// container or it was killed (the node went down under it), or the pod failed as a whole.
func podAttempts(pod *corev1.Pod, planName string) (attempts []lifecyclev1alpha1.FailedAttempt, interrupted bool) {
	for _, status := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		ended := status.State.Terminated
		if ended == nil {
			// A container that was started again in the same pod: how it ended before.
			ended = status.LastTerminationState.Terminated
		}
		if ended == nil || ended.ExitCode == 0 {
			continue
		}

		attempt := lifecyclev1alpha1.FailedAttempt{
			Node: pod.Spec.NodeName, Plan: planName, Pod: pod.Name, Container: status.Name,
			ExitCode: &ended.ExitCode, Reason: ended.Reason, Message: shorten(ended.Message),
		}
		if !ended.FinishedAt.IsZero() {
			attempt.At = &ended.FinishedAt
		}
		attempts = append(attempts, attempt)

		// The step itself ends with 1 and says why, or with planbuilder.TrialFallbackExitCode on a node that fell back
		// from its trial boot. Everything else is the step not having ended by itself: 255 with reason Unknown (the
		// kubelet no longer finds the container), 137 and 143 (killed).
		if status.Name == upgradeContainer && ended.ExitCode != 1 && ended.ExitCode != planbuilder.TrialFallbackExitCode {
			interrupted = true
		}
	}

	if len(attempts) == 0 && pod.Status.Phase == corev1.PodFailed {
		return []lifecyclev1alpha1.FailedAttempt{{
			Node: pod.Spec.NodeName, Plan: planName, Pod: pod.Name, Reason: pod.Status.Reason, Message: shorten(pod.Status.Message),
		}}, true
	}

	return attempts, interrupted
}

const (
	interruptionNotKnown = iota
	interruptionWasReboot
	interruptionWasFailure
)

// interruptionOutcome says what an interruption of the upgrade step on a node was, from the pods of the same plan
// that came after it on that node (oldest first).
//
// judgeRunning lets a step that is still running after rebootOutcomeAfter count as the upgrade done again. Not so for a plan
// with a trial boot: there the step after the reboot waits until the trial is confirmed (up to the trial timeout), so only
// how it ends tells: success or a fallback, the reboot; another error or another interruption, a failure.
func interruptionOutcome(later []*corev1.Pod, now time.Time, judgeRunning bool) int {
	for _, next := range later {
		if next.Status.Phase == corev1.PodSucceeded {
			return interruptionWasReboot
		}

		started := false
		for _, status := range next.Status.ContainerStatuses {
			if status.Name != upgradeContainer {
				continue
			}
			switch {
			case status.State.Terminated != nil && status.State.Terminated.ExitCode == 0:
				return interruptionWasReboot
			case status.State.Terminated != nil && status.State.Terminated.ExitCode == planbuilder.TrialFallbackExitCode:
				// The node came back from the reboot into its trial boot, which then fell back: the interruption was
				// the reboot of the upgrade, and the fallback is reported by the pods that found it.
				return interruptionWasReboot
			case status.State.Terminated != nil || status.LastTerminationState.Terminated != nil:
				return interruptionWasFailure
			case status.State.Running != nil:
				if judgeRunning && now.Sub(status.State.Running.StartedAt.Time) > rebootOutcomeAfter {
					return interruptionWasFailure
				}
				started = true
			}
		}

		if next.Status.Phase != corev1.PodFailed || started {
			// This pod has not got far enough to tell.
			return interruptionNotKnown
		}
		// A pod that failed before its upgrade step began (a drain that failed on a node that had just come back)
		// says nothing about the system the node runs: the pod after it does.
	}

	return interruptionNotKnown
}

func shorten(message string) string {
	message = strings.TrimSpace(message)
	if len(message) > attemptMessageLimit {
		return message[:attemptMessageLimit] + " ..."
	}
	return message
}

// describeAttempts says, for the nodes that the plan is being applied on, that attempts have ended without success
// and that the job goes on. Empty when there is nothing to say.
func describeAttempts(attempts []lifecyclev1alpha1.FailedAttempt, applying []string) string {
	perNode := map[string]int{}
	last := map[string]lifecyclev1alpha1.FailedAttempt{}
	pods := map[string]bool{}
	for _, a := range attempts {
		if !slices.Contains(applying, a.Node) {
			continue
		}
		if !pods[a.Pod] {
			pods[a.Pod] = true
			perNode[a.Node]++
		}
		if before, ok := last[a.Node]; !ok || before.At.Before(a.At) {
			last[a.Node] = a
		}
	}
	if len(last) == 0 {
		return ""
	}

	nodes := slices.Sorted(maps.Keys(last))
	parts := make([]string, 0, len(nodes))
	for _, node := range nodes {
		a := last[node]
		what := "its pod failed"
		if a.Container != "" {
			what = fmt.Sprintf("container %s ended with exit code %d", a.Container, *a.ExitCode)
		}
		if a.Reason != "" {
			what += " (" + a.Reason + ")"
		}
		parts = append(parts, fmt.Sprintf("%s: %d, the last at %s, %s", node, perNode[node], a.At.UTC().Format(time.RFC3339), what))
	}

	return ". Attempts that ended without success, after which the job started again by itself: " + strings.Join(parts, "; ")
}

// trialFallbacks returns the newest attempt of each node whose upgrade step found the node fallen back from the trial
// boot of the target operating system, in the order of the nodes' names.
func trialFallbacks(attempts []lifecyclev1alpha1.FailedAttempt) []lifecyclev1alpha1.FailedAttempt {
	last := map[string]lifecyclev1alpha1.FailedAttempt{}
	for _, a := range attempts {
		if a.ExitCode == nil || !planbuilder.IsTrialFallback(a.Container, *a.ExitCode, a.Message) {
			continue
		}
		if before, ok := last[a.Node]; !ok || (before.At != nil && a.At != nil && before.At.Before(a.At)) {
			last[a.Node] = a
		}
	}
	out := make([]lifecyclev1alpha1.FailedAttempt, 0, len(last))
	for _, node := range slices.Sorted(maps.Keys(last)) {
		out = append(out, last[node])
	}
	return out
}

// describeFailedNodes describes the state in which the failed jobs of the given SUC Plan left their nodes.
func (p *SUCPlanReconciler) describeFailedNodes(ctx context.Context, plan *upgradecattlev1.Plan) (string, error) {
	if len(plan.Status.Applying) == 0 {
		return "", nil
	}

	nodes := &corev1.NodeList{}
	if err := p.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("listing nodes: %w", err)
	}

	var cordoned, gone []string
	for _, applying := range plan.Status.Applying {
		// SUC lists the nodes that a Plan is applied on by their hostname.
		i := slices.IndexFunc(nodes.Items, func(node corev1.Node) bool {
			return node.Name == applying || node.Labels[corev1.LabelHostname] == applying
		})

		switch {
		case i < 0:
			gone = append(gone, applying)
		case nodes.Items[i].Spec.Unschedulable:
			cordoned = append(cordoned, applying)
		}
	}

	var note string
	if len(cordoned) > 0 {
		note += fmt.Sprintf(". Still cordoned: %s", strings.Join(cordoned, ", "))
	}
	if len(gone) > 0 {
		note += fmt.Sprintf(". No longer part of the cluster: %s", strings.Join(gone, ", "))
	}

	return note, nil
}

// parsePhaseStatusFromPlan parses the SUC Plan's status to a PhaseStatus.
func parsePhaseStatusFromPlan(p *upgradecattlev1.Plan) *upgrade.PhaseStatus {
	var complete *genericcondition.GenericCondition
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == string(upgradecattlev1.PlanComplete) {
			complete = &p.Status.Conditions[i]
			break
		}
	}

	// SUC also uses the reason of an incomplete Plan to tell how far it got with it,
	// e.g. "Resolved" or "SyncJob". Only a failed job is a failure of the Plan.
	//
	// SUC keeps the nodes of a failed job in the list of nodes that the Plan is applied on
	// and does not start another job for them, so the failure has to be looked at first.
	if complete != nil && complete.Status == corev1.ConditionFalse && complete.Reason == planReasonJobFailed {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeFailed,
			Message: fmt.Sprintf("Plan %s failed: %s", p.Name, complete.Message),
		}
	}

	if len(p.Status.Applying) > 0 {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeInProgress,
			Message: fmt.Sprintf("Plan %s is currently applying on: %s", p.Name, p.Status.Applying),
		}
	}

	if complete != nil && complete.Status == corev1.ConditionTrue {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.PlanComplete,
			Message: fmt.Sprintf("Plan %s execution completed successfully", p.Name),
		}
	}

	return &upgrade.PhaseStatus{
		State:   lifecyclev1alpha1.UpgradeInProgress,
		Message: fmt.Sprintf("Plan %s execution in progress", p.Name),
	}
}
