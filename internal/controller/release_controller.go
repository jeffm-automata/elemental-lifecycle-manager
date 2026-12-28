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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/manifest/api"
	"go.yaml.in/yaml/v3"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/helm"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/preflight"
	releasecache "github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	corev1 "k8s.io/api/core/v1"
)

const requeueInterval = 30 * time.Second

// preflightRetryInterval is the time after which failed pre-flight checks are made again.
const preflightRetryInterval = time.Minute

// preflightSettleInterval is the time after which checks without a verdict are made again: the free space of a
// node is compared with a reading that is at least preflight.SettleAfter old. The two seconds on top cover the
// time of the last run being kept in whole seconds.
const preflightSettleInterval = preflight.SettleAfter + 2*time.Second

// PreflightRunner makes the checks that run before an upgrade changes anything.
type PreflightRunner interface {
	Run(ctx context.Context, release *lifecyclev1alpha1.Release) *lifecyclev1alpha1.PreflightStatus
}

const (
	// eventReasonUpgradeFailed is the reason of the events emitted when an upgrade condition fails.
	eventReasonUpgradeFailed = "UpgradeFailed"
	// eventActionUpgrade is the action of the events emitted about the upgrade to a release.
	eventActionUpgrade = "Upgrade"
)

// ReleaseReconciler reconciles a Release object
type ReleaseReconciler struct {
	client.Client
	Scheme *k8sruntime.Scheme

	RetrieveManifest   func(ctx context.Context, registry, version string) (*resolver.ResolvedManifest, error)
	Pipeline           *upgrade.Pipeline
	AutoUpgradeHandler upgrade.PhaseHandler

	// RawManifests holds the raw core manifest used by the LCM self-upgrade phase. Ensures that between
	// self-upgrade reconciliations we do not needlessly fetch the core manifest again.
	RawManifests map[string][]byte

	// ChartVersion is the version of the Elemental Lifecycle Manager chart that this process was deployed from.
	ChartVersion string

	// HelmClient is used to inspect the Helm releases installed on the cluster.
	HelmClient helm.Client

	// Recorder emits events about the Release resource. Optional.
	Recorder events.EventRecorder

	// OnePassUpgrade makes in place upgrades bring a node to the operating system and the Kubernetes version
	// of a release in one visit instead of two. Off by default.
	OnePassUpgrade bool

	// AgentHandoff selects the pods that are evicted from a node that is cordoned and not drained, before its
	// upgrade job reboots or restarts it: Rancher's cluster agent by default (plan.DefaultHandoffSelector).
	// Nil switches the handoff off. AgentHandoffTimeout bounds those evictions; zero means the default.
	AgentHandoff        *metav1.LabelSelector
	AgentHandoffTimeout time.Duration
	// OSUpgrade holds the trial boot settings of the OS plans (plan.OSUpgrade without the release manifest, which
	// comes from the Release). The zero value upgrades without a trial boot.
	OSUpgrade plan.OSUpgrade

	// NodesAsked is set when the nodes are asked what they run (the node probe of the operating system phase). The
	// progress of the Replace strategy then counts a node as replaced only when it runs the operating system image
	// of the release, as the Kubernetes phase does (reconcilers.ReplacedNodes).
	NodesAsked bool

	// Preflight makes the checks that run before an upgrade changes anything. Optional: without it an upgrade
	// starts unchecked, as it did before the checks existed.
	Preflight PreflightRunner

	// Now returns the current time. Nil means time.Now.
	Now func() time.Time

	// Attempts holds the attempts of upgrade jobs that ended without success, as the plan reconciler saw them
	// during this reconcile. They are kept in the status of the Release. Nil: nothing is kept.
	Attempts *reconcilers.AttemptLog
}

// +kubebuilder:rbac:groups=lifecycle.suse.com,resources=releases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=lifecycle.suse.com,resources=releases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=lifecycle.suse.com,resources=releases/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;watch;list;patch
// +kubebuilder:rbac:groups="",resources=nodes/proxy,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=kube-system,resources=secrets,verbs=create;update;patch
// +kubebuilder:rbac:groups=upgrade.cattle.io,resources=plans,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=helm.cattle.io,resources=helmcharts,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=list
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:urls=/version,verbs=get

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *ReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling Release")

	release := &lifecyclev1alpha1.Release{}
	if err := r.Get(ctx, req.NamespacedName, release); err != nil {
		if apierrors.IsNotFound(err) {
			// The Release was deleted: the node probe plans it made go with it (removeOrphanProbePlans), and nodes
			// cordoned for a step of a plan that is gone are made schedulable again (ReleaseStaleStepCordons).
			return ctrl.Result{}, errors.Join(r.removeOrphanProbePlans(ctx), reconcilers.ReleaseStaleStepCordons(ctx, r.Client, time.Now()))
		}
		logger.Error(err, "unable to fetch Release")
		return ctrl.Result{}, err
	}

	// Probe plans of a Release that was deleted while the controller did not run are removed with the next one.
	if err := r.removeOrphanProbePlans(ctx); err != nil {
		logger.Error(err, "unable to remove the node probe plans of deleted Releases")
	}
	// A node cordoned for a step of a plan that is gone (the phase ended, the plan was replaced or deleted).
	if err := reconcilers.ReleaseStaleStepCordons(ctx, r.Client, time.Now()); err != nil {
		logger.Error(err, "unable to release the nodes cordoned for a step of a plan that is gone")
	}

	// Store original Release resource status before any reconciliation has been done
	originalStatus := release.Status.DeepCopy()
	result, err := r.reconcileNormal(ctx, release)

	// Ensure that a change to the state of the Release resource has actually been done
	// before doing any Release resource updates
	if !equality.Semantic.DeepEqual(*originalStatus, release.Status) {
		if statusErr := r.updateReleaseStatus(ctx, req.NamespacedName, release.Status); statusErr != nil {
			return ctrl.Result{}, errors.Join(err, statusErr)
		}

		r.recordFailures(release, originalStatus.Conditions)
	}

	// Handle reconcileNormal errors only when the Release status has been updated (if needed).
	if err != nil {
		return ctrl.Result{}, err
	}

	return result, nil
}

// recordFailures emits a warning event for every upgrade condition of the Release that has
// failed, or that has failed for another reason, since the given previous conditions.
func (r *ReleaseReconciler) recordFailures(release *lifecyclev1alpha1.Release, previous []metav1.Condition) {
	if r.Recorder == nil {
		return
	}

	for _, cond := range release.Status.Conditions {
		// The 'Applied' condition only repeats which of the other conditions has failed.
		if cond.Type == lifecyclev1alpha1.ConditionApplied || cond.Reason != lifecyclev1alpha1.UpgradeFailed {
			continue
		}

		before := apimeta.FindStatusCondition(previous, cond.Type)
		if before != nil && before.Reason == cond.Reason && before.Message == cond.Message {
			continue
		}

		r.Recorder.Eventf(release, nil, corev1.EventTypeWarning, eventReasonUpgradeFailed, eventActionUpgrade,
			"%s: %s", cond.Type, cond.Message)
	}
}

func (r *ReleaseReconciler) reconcileNormal(ctx context.Context, release *lifecyclev1alpha1.Release) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Upgrade to the platform requested",
		"version", release.Spec.Version,
		"registry", release.Spec.Registry)

	if release.Status.ObservedGeneration != release.Generation {
		release.Status.ObservedGeneration = release.Generation
		release.Status.Conditions = nil
		// The outcome of the checks and the progress belong to the generation that they were made for.
		release.Status.Preflight = nil
		release.Status.Progress = nil
		release.Status.FailedAttempts = nil
		release.Status.TrialFallbacks = nil
		if release.Status.Version != "" && release.Status.Version == release.Spec.Version {
			// The Release was edited without a change of its version, which is applied: what can differ is
			// the configuration of its components. No node is visited for that.
			logger.Info("The version is applied already, reconciling the configuration of the components only",
				"version", release.Spec.Version)
			markNodePhasesApplied(release, r.Pipeline.Phases())
		}
		if r.Preflight != nil && !componentsOnly(release, r.Pipeline.Phases()) {
			setCondition(release, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionFalse,
				lifecyclev1alpha1.UpgradePending, "Waiting for the checks that run before the upgrade")
		}
		initializePendingConditions(release, r.Pipeline.Phases())

		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	// A release that is applied stays applied. The phases are still reconciled, because a machine may have joined
	// the cluster since, from a node image of an older release: bringing it to the release is the state of that
	// machine (status.catchUp), not a new upgrade. The conditions and the progress of the upgrade that has ended
	// are kept as they are, so that nobody reads "in progress, 99%" for a cluster that was upgraded hours ago.
	wasApplied := releaseApplied(release)
	var appliedConditions []metav1.Condition
	var appliedProgress *lifecyclev1alpha1.ReleaseProgress
	if wasApplied {
		appliedConditions = slices.Clone(release.Status.Conditions)
		appliedProgress = release.Status.Progress.DeepCopy()
	}

	// config is known once the release manifest has been resolved; the progress is computed with what is known.
	var config *upgrade.Config
	defer func() {
		r.keepAttempts(release)
		updateAppliedCondition(release, r.Pipeline.Phases())
		if wasApplied {
			r.keepApplied(ctx, release, appliedConditions, appliedProgress, config)
			return
		}
		release.Status.CatchUp = nil
		r.updateProgress(ctx, release, config)
	}()

	configOnly := componentsOnly(release, r.Pipeline.Phases())

	if r.Preflight != nil && !configOnly {
		if blocked, again := r.runPreflight(ctx, release); blocked {
			return ctrl.Result{RequeueAfter: again}, nil
		}
	}

	if !apimeta.IsStatusConditionTrue(release.Status.Conditions, upgrade.PhaseLCM.ConditionType()) {
		status, err := r.autoUpgrade(ctx, release, configOnly)
		if err != nil {
			return ctrl.Result{}, err
		}

		if s := status.State; s != lifecyclev1alpha1.UpgradeSucceeded && s != lifecyclev1alpha1.UpgradeSkipped {
			if s == lifecyclev1alpha1.UpgradeFailed {
				if configOnly {
					// A change of the configuration is reported as failed while its Helm job is still
					// retried: look again, the job may succeed.
					return ctrl.Result{RequeueAfter: requeueInterval}, nil
				}
				return ctrl.Result{}, nil
			}
			return ctrl.Result{RequeueAfter: requeueInterval}, nil
		}
	}

	manifest, err := r.getOrRetrieveManifest(ctx, release)
	if err != nil {
		setCondition(release, lifecyclev1alpha1.ConditionManifestResolved, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradeFailed, fmt.Sprintf("Failed to retrieve release manifest: %v", err))
		return ctrl.Result{}, fmt.Errorf("retrieving release manifest: %w", err)
	}

	setCondition(release, lifecyclev1alpha1.ConditionManifestResolved, metav1.ConditionTrue,
		lifecyclev1alpha1.UpgradeSucceeded, "Release manifest retrieved successfully")

	config, err = r.parseUpgradeConfig(ctx, manifest, release)
	if err != nil {
		config = nil
		if configErr, ok := errors.AsType[upgrade.ConfigError](err); ok {
			logger.Info("Invalid upgrade configuration", "error", configErr.Error())

			setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse,
				lifecyclev1alpha1.UpgradeFailed, configErr.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("parsing upgrade config: %w", err)
	}

	config.ComponentsOnly = configOnly

	if r.OnePassUpgrade && !configOnly {
		// Plans of another version of this Release may still be at work on a node: the Release was changed while
		// it was applied, or a node that joined later is being brought to the version before. Their nodes are
		// cordoned, and deleting such a plan would leave them so. Nothing of this version starts beside them.
		waiting, err := r.settleSupersededPlans(ctx, release.Name, config.ReleaseVersion)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("handling plans of other versions: %w", err)
		}
		if waiting != "" {
			logger.Info("Waiting for plans of another version", "plans", waiting)
			setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse,
				lifecyclev1alpha1.UpgradeInProgress, waiting)
			return ctrl.Result{RequeueAfter: requeueInterval}, nil
		}
	}

	// Clean up plans from previous versions before creating new ones
	if release.Status.Version != "" && release.Status.Version != config.ReleaseVersion {
		if err := r.cleanupOldVersionPlans(ctx, release.Name, release.Status.Version); err != nil {
			logger.Error(err, "Failed to cleanup old version plans", "oldVersion", release.Status.Version)
			return ctrl.Result{}, fmt.Errorf("cleaning up plans for version %s: %w", release.Status.Version, err)
		}
	}

	result, err := r.Pipeline.Reconcile(ctx, config)
	updatePhaseConditions(release, result)
	if err != nil {
		setPhaseConditionFromError(release, err)
		return ctrl.Result{}, fmt.Errorf("reconciling upgrade: %w", err)
	}

	if result.AllComplete() {
		release.Status.Version = config.ReleaseVersion
		return ctrl.Result{}, nil
	}

	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// releaseApplied reports whether the version that the Release asks for is applied, for its current generation.
func releaseApplied(release *lifecyclev1alpha1.Release) bool {
	return release.Status.Version != "" && release.Status.Version == release.Spec.Version &&
		release.Status.ObservedGeneration == release.Generation &&
		apimeta.IsStatusConditionTrue(release.Status.Conditions, lifecyclev1alpha1.ConditionApplied)
}

// keepApplied is called at the end of a reconcile of a Release that was applied when the reconcile began. What the
// phases have just reported about nodes that are not on the release goes to status.catchUp; the conditions and
// the progress are put back as they were.
func (r *ReleaseReconciler) keepApplied(ctx context.Context, release *lifecyclev1alpha1.Release, conditions []metav1.Condition,
	progress *lifecyclev1alpha1.ReleaseProgress, config *upgrade.Config) {
	conditionTypes := []string{upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved}
	for _, phase := range r.Pipeline.Phases() {
		conditionTypes = append(conditionTypes, phase.ConditionType())
	}

	var messages []string
	failed := false
	for _, conditionType := range conditionTypes {
		cond := apimeta.FindStatusCondition(release.Status.Conditions, conditionType)
		if cond == nil || cond.Status == metav1.ConditionTrue {
			continue
		}
		failed = failed || cond.Reason == lifecyclev1alpha1.UpgradeFailed
		messages = append(messages, fmt.Sprintf("%s: %s", strings.TrimSuffix(conditionType, "Upgraded"), cond.Message))
	}

	release.Status.Conditions = conditions
	release.Status.Progress = progress
	if progress == nil {
		// Applied by a Lifecycle Manager that did not report progress.
		r.updateProgress(ctx, release, config)
	}

	if len(messages) == 0 {
		release.Status.CatchUp = nil
		r.recountNodes(ctx, release, 0)
		return
	}

	catchUp := &lifecyclev1alpha1.CatchUpStatus{Message: strings.Join(messages, "; "), Failed: failed, Nodes: r.nodesBehind(ctx, release, config)}
	r.recountNodes(ctx, release, len(catchUp.Nodes))
	if previous := release.Status.CatchUp; previous != nil && previous.Since != nil {
		catchUp.Since = previous.Since
	} else {
		now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
		catchUp.Since = &now
	}
	release.Status.CatchUp = catchUp
}

// recountNodes brings the node counts of the progress of an applied Release to the nodes that the cluster has
// now: a cluster that was upgraded with five nodes and has four since must not read "5 of 5 nodes upgraded" (RUN-D,
// finding 11). behind is the number of nodes that are being brought to the release (status.catchUp); the others
// count as upgraded. The percentage and the phase of the upgrade that has ended are not touched.
func (r *ReleaseReconciler) recountNodes(ctx context.Context, release *lifecyclev1alpha1.Release, behind int) {
	progress := release.Status.Progress
	if progress == nil || progress.Percent != 100 {
		return
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil || len(nodes.Items) == 0 {
		return
	}

	total := int32(len(nodes.Items))
	upgraded := total - int32(behind)
	if upgraded < 0 {
		upgraded = 0
	}
	if progress.NodesTotal == total && progress.NodesUpgraded == upgraded {
		return
	}

	progress.NodesTotal, progress.NodesUpgraded = total, upgraded
	progress.Summary = fmt.Sprintf("%d of %d nodes upgraded (%d%%), phase %s", upgraded, total, progress.Percent, progress.Phase)
}

// keepAttempts moves the failed attempts that the plan reconciler saw into the status of the Release: the newest
// last, each pod and container once, at most MaxFailedAttempts.
func (r *ReleaseReconciler) keepAttempts(release *lifecyclev1alpha1.Release) {
	if r.Attempts == nil {
		return
	}

	seen := r.Attempts.Drain()
	keepTrialFallbacks(release, seen)
	// A fallen-back node whose upgrade is tried again on request is no longer named as fallen back. The attempts of
	// the same reconcile may still show the fallback that was retried, so this comes after them.
	for _, retried := range r.Attempts.DrainRetries() {
		release.Status.TrialFallbacks = slices.DeleteFunc(release.Status.TrialFallbacks, func(f lifecyclev1alpha1.TrialFallback) bool {
			return f.Node == retried.Node && f.Plan == retried.Plan
		})
	}
	if len(release.Status.TrialFallbacks) == 0 {
		release.Status.TrialFallbacks = nil
	}
	if len(seen) == 0 {
		return
	}

	kept := slices.Clone(release.Status.FailedAttempts)
	for _, attempt := range seen {
		known := slices.ContainsFunc(kept, func(k lifecyclev1alpha1.FailedAttempt) bool {
			return k.Pod == attempt.Pod && k.Container == attempt.Container
		})
		if !known {
			kept = append(kept, attempt)
		}
	}
	if len(kept) == len(release.Status.FailedAttempts) {
		return
	}

	slices.SortStableFunc(kept, func(a, b lifecyclev1alpha1.FailedAttempt) int {
		switch {
		case a.At == nil || b.At == nil:
			return 0
		default:
			return a.At.Compare(b.At.Time)
		}
	})
	if len(kept) > lifecyclev1alpha1.MaxFailedAttempts {
		kept = kept[len(kept)-lifecyclev1alpha1.MaxFailedAttempts:]
	}
	release.Status.FailedAttempts = kept
}

// keepTrialFallbacks records, once per node and plan, the nodes that the attempts show fallen back from the trial boot
// of their new operating system, with the phase of the plan.
func keepTrialFallbacks(release *lifecyclev1alpha1.Release, attempts []lifecyclev1alpha1.FailedAttempt) {
	for _, a := range attempts {
		if a.ExitCode == nil || !plan.IsTrialFallback(a.Container, *a.ExitCode, a.Message) {
			continue
		}
		known := slices.ContainsFunc(release.Status.TrialFallbacks, func(f lifecyclev1alpha1.TrialFallback) bool {
			return f.Node == a.Node && f.Plan == a.Plan
		})
		if known {
			continue
		}
		phase := string(upgrade.PhaseOS)
		if !plan.IsOS(a.Plan) {
			phase = string(upgrade.PhaseKubernetes)
		}
		release.Status.TrialFallbacks = append(release.Status.TrialFallbacks, lifecyclev1alpha1.TrialFallback{
			Node: a.Node, Phase: phase, Plan: a.Plan, Message: a.Message, At: a.At,
		})
	}
}

// nodesBehind names the nodes that do not run the release: their kubelet reports another Kubernetes version, or
// they have said that they run another operating system image, or they have not said what they run. The last two
// are only known when the nodes are asked (the node probe); without it the operating system is not looked at.
func (r *ReleaseReconciler) nodesBehind(ctx context.Context, release *lifecyclev1alpha1.Release, config *upgrade.Config) []string {
	if config == nil {
		return nil
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil
	}

	var answers map[string]nodeprobe.Result
	cache := &releasecache.ManifestCache{Client: r.Client}
	if stored, found, err := cache.GetValue(ctx, release.Namespace, reconcilers.ProbeKey(config.ReleaseVersion)); err == nil && found {
		_ = json.Unmarshal([]byte(stored), &answers)
	}

	var behind []string
	for _, node := range nodes.Items {
		kubernetesBehind := config.Kubernetes != nil && config.Kubernetes.Version != "" &&
			!reconcilers.KubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, config.Kubernetes.Version)

		osBehind := false
		if answers != nil && config.OS != nil {
			answer, asked := answers[node.Name]
			osBehind = !asked || answer.Error != "" || !nodeprobe.SameImage(answer.OSImage, config.OS.Image)
		}

		if kubernetesBehind || osBehind {
			behind = append(behind, node.Name)
		}
	}
	slices.Sort(behind)

	return behind
}

// mapNodeToRelease makes the Release be looked at when a node joins or leaves the cluster: a machine that joins
// after the release was applied may have to be brought to it.
func (r *ReleaseReconciler) mapNodeToRelease(ctx context.Context, _ client.Object) []ctrl.Request {
	releaseList := &lifecyclev1alpha1.ReleaseList{}
	if err := r.List(ctx, releaseList); err != nil {
		return nil
	}

	requests := make([]ctrl.Request, 0, len(releaseList.Items))
	for i := range releaseList.Items {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&releaseList.Items[i])})
	}
	return requests
}

// runPreflight makes the checks that run before an upgrade changes anything, unless they have passed for this
// generation of the Release, and reports whether the upgrade is blocked by them.
//
// The outcome is written to status.preflight and to the PreflightPassed condition. While a check fails nothing is
// started; the caller looks again later, so that the upgrade starts by itself when the cause is gone.
//
// A Lifecycle Manager that takes over an upgrade which an older version has already started on the nodes or the
// charts does not hold it up: stopping an upgrade half way is worse than not having checked it.
//
// The checks are made at most once per interval (preflightSettleInterval without a verdict, preflightRetryInterval
// after a failure), whatever asks for the reconcile. Every run writes status.preflight.checkedAt, and that write is
// itself an event for the watch on the Release: without the interval one run started the next, every two seconds,
// each reading the kubelet statistics of every node (RUN-D, finding 3). Between two runs the outcome of the last one
// stands. It returns whether the upgrade is held, and after what time to look again.
func (r *ReleaseReconciler) runPreflight(ctx context.Context, release *lifecyclev1alpha1.Release) (bool, time.Duration) {
	if apimeta.IsStatusConditionTrue(release.Status.Conditions, lifecyclev1alpha1.ConditionPreflightPassed) {
		return false, 0
	}

	if upgradeStarted(release, r.Pipeline.Phases()) {
		setCondition(release, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionTrue, lifecyclev1alpha1.UpgradeSkipped,
			"The upgrade had started before a Lifecycle Manager with pre-flight checks took over; it is not held up")
		return false, 0
	}

	if wait := r.preflightNotDueFor(release); wait > 0 {
		return true, wait
	}

	status := r.Preflight.Run(ctx, release)
	release.Status.Preflight = status

	if status != nil && status.Pending {
		// No verdict yet: nothing failed, and nothing may start. The upgrade is not reported as failed.
		setCondition(release, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradePending, preflight.Summary(status))
		return true, preflightSettleInterval
	}

	if status == nil || status.Passed {
		setCondition(release, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionTrue,
			lifecyclev1alpha1.UpgradeSucceeded, preflight.Summary(status))
		return false, 0
	}

	log.FromContext(ctx).Info("Pre-flight checks failed, the upgrade does not start", "version", release.Spec.Version,
		"reason", preflight.Summary(status))
	setCondition(release, lifecyclev1alpha1.ConditionPreflightPassed, metav1.ConditionFalse,
		lifecyclev1alpha1.UpgradeFailed, preflight.Summary(status))

	return true, preflightRetryInterval
}

// preflightNotDueFor returns how long the outcome of the last run of the checks still stands. Zero when the checks
// have not been made for this generation of the Release, or when the last run is old enough.
func (r *ReleaseReconciler) preflightNotDueFor(release *lifecyclev1alpha1.Release) time.Duration {
	last := release.Status.Preflight
	if last == nil || last.CheckedAt == nil || last.Passed || last.Version != release.Spec.Version ||
		apimeta.FindStatusCondition(release.Status.Conditions, lifecyclev1alpha1.ConditionPreflightPassed) == nil {
		return 0
	}

	interval := preflightRetryInterval
	if last.Pending {
		interval = preflightSettleInterval
	}

	now := time.Now
	if r.Now != nil {
		now = r.Now
	}

	since := now().Sub(last.CheckedAt.Time)
	if since < 0 || since >= interval {
		// A time in the future is a clock that was set back: do not wait on it.
		return 0
	}

	return interval - since
}

// autoUpgrade upgrades the LCM charts to the target release and returns the resulting LCM phase status.
func (r *ReleaseReconciler) autoUpgrade(ctx context.Context, release *lifecyclev1alpha1.Release, configOnly bool) (*upgrade.PhaseStatus, error) {
	config, err := r.prepareAutoUpgradeConfig(ctx, release)
	if err != nil {
		if configErr, ok := errors.AsType[upgrade.ConfigError](err); ok {
			log.FromContext(ctx).Info("Invalid LCM upgrade configuration", "error", configErr.Error())
			setCondition(release, upgrade.PhaseLCM.ConditionType(), metav1.ConditionFalse,
				lifecyclev1alpha1.UpgradeFailed, configErr.Error())
			return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeFailed, Message: configErr.Error()}, nil
		}
		return nil, fmt.Errorf("preparing LCM upgrade config: %w", err)
	}

	config.ComponentsOnly = configOnly

	status, err := r.AutoUpgradeHandler.Reconcile(ctx, config)
	if err != nil {
		log.FromContext(ctx).Error(err, "LCM upgrade failed")
		setCondition(release, upgrade.PhaseLCM.ConditionType(), metav1.ConditionFalse, lifecyclev1alpha1.UpgradeFailed, err.Error())
		return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeFailed, Message: err.Error()}, nil
	}

	// Safeguard against prematurely reporting a successful upgrade before the target LCM version is running.
	// TODO(ivpe): confirmTakeover only compares chart versions. If the new LCM process updates its own chart
	// (e.g. to apply a runtime property the previous process did not know about), the resulting rollout would
	// not be detected and the outgoing process may start the upgrade pipeline with its previous configuration.
	// Based on this, a more sophisticated guard would be needed to be implemented long-term.
	status = r.confirmTakeover(status, config)
	updatePhaseCondition(release, upgrade.PhaseLCM, status)
	return status, nil
}

// confirmTakeover confirms whether the current LCM process is running a version that is defined in the desired
// upgrade config. Returns 'InProgress' when the LCM charts are upgraded but the current process runs a different
// version, indicating that the LCM pod has not yet been replaced. In all other cases the status is returned unchanged.
func (r *ReleaseReconciler) confirmTakeover(status *upgrade.PhaseStatus, config *upgrade.Config) *upgrade.PhaseStatus {
	if status.State != lifecyclev1alpha1.UpgradeSucceeded || r.ChartVersion == "" {
		return status
	}

	for _, c := range config.HelmCharts[upgrade.PhaseLCM] {
		if c.Chart.Chart == upgrade.LCMChartName && c.Chart.Version != r.ChartVersion {
			return &upgrade.PhaseStatus{
				State:   lifecyclev1alpha1.UpgradeInProgress,
				Message: fmt.Sprintf("Waiting for a running process with %s version", c.Chart.Version),
			}
		}
	}

	return status
}

func runtimeHelmChartConfigs(release *lifecyclev1alpha1.Release) map[string]upgrade.RuntimeHelmChartConfig {
	componentConfig := release.Spec.ComponentConfig
	if componentConfig == nil {
		return nil
	}

	var configs map[string]upgrade.RuntimeHelmChartConfig
	for _, c := range componentConfig.Helm {
		var secretRef *upgrade.RuntimeSecretValueSource
		if ref := c.ValuesFrom.SecretRef; ref != nil {
			secretRef = &upgrade.RuntimeSecretValueSource{Name: ref.Name, Keys: ref.Keys}
		}

		if configs == nil {
			configs = make(map[string]upgrade.RuntimeHelmChartConfig)
		}

		configs[c.Chart] = upgrade.RuntimeHelmChartConfig{
			PriorityUpgrade: c.PriorityUpgrade,
			Values:          c.Values,
			ValuesFrom:      upgrade.RuntimeHelmChartValuesFrom{SecretRef: secretRef},
		}
	}
	return configs
}

// prepareAutoUpgradeConfig parses a Release instance and creates an upgrade.Config for the purpose of self-upgrading LCM
// by focusing only on LCM charts.
func (r *ReleaseReconciler) prepareAutoUpgradeConfig(ctx context.Context, release *lifecyclev1alpha1.Release) (*upgrade.Config, error) {
	data, err := r.getOrRetrieveRawCoreManifest(ctx, release)
	if err != nil {
		return nil, err
	}

	var core struct {
		Components struct {
			Helm struct {
				Charts []struct {
					Chart      string         `yaml:"chart"`
					Repository string         `yaml:"repository"`
					Version    string         `yaml:"version"`
					Values     map[string]any `yaml:"values"`
					DependsOn  []struct {
						Name string `yaml:"name"`
						Type string `yaml:"type"`
					} `yaml:"dependsOn"`
				} `yaml:"charts"`
				Repositories []struct {
					Name string `yaml:"name"`
					URL  string `yaml:"url"`
				} `yaml:"repositories"`
			} `yaml:"helm"`
		} `yaml:"components"`
	}

	if err := yaml.Unmarshal(data, &core); err != nil {
		return nil, fmt.Errorf("parsing partial core manifest: %w", err)
	}

	var coreHelm api.Helm
	for _, c := range core.Components.Helm.Charts {
		deps := make([]api.HelmChartDependency, 0, len(c.DependsOn))
		for _, d := range c.DependsOn {
			deps = append(deps, api.HelmChartDependency{Name: d.Name, Type: api.DependencyType(d.Type)})
		}

		coreHelm.Charts = append(coreHelm.Charts, &api.HelmChart{
			Chart: c.Chart, Repository: c.Repository, Version: c.Version, Values: c.Values, DependsOn: deps,
		})
	}

	for _, repo := range core.Components.Helm.Repositories {
		coreHelm.Repositories = append(coreHelm.Repositories, &api.HelmRepository{Name: repo.Name, URL: repo.URL})
	}

	return upgrade.NewSelfUpgradeConfig(
		types.NamespacedName{Name: release.Name, Namespace: release.Namespace},
		release.Spec.Version,
		&coreHelm,
		runtimeHelmChartConfigs(release),
	)
}

// getOrRetrieveRawCoreManifest returns the raw core manifest bytes for the Release that triggered the upgrade.
func (r *ReleaseReconciler) getOrRetrieveRawCoreManifest(ctx context.Context, release *lifecyclev1alpha1.Release) ([]byte, error) {
	imageRef := fmt.Sprintf("%s:%s", release.Spec.Registry, release.Spec.Version)
	if data, ok := r.RawManifests[imageRef]; ok {
		return data, nil
	}

	data, err := releasecache.ReadRawCoreManifest(ctx, imageRef)
	if err != nil {
		return nil, fmt.Errorf("reading core manifest: %w", err)
	}

	r.RawManifests[imageRef] = data
	return data, nil
}

// updateReleaseStatus persists the specified release status using the latest Release resource state.
// Additionally it retries when hitting a release status update conflict, as the Release resource may have been modified
// between the reconciler's initial fetch and the status update.
func (r *ReleaseReconciler) updateReleaseStatus(ctx context.Context, namespacedName types.NamespacedName, status lifecyclev1alpha1.ReleaseStatus) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &lifecyclev1alpha1.Release{}
		if err := r.Get(ctx, namespacedName, latest); err != nil {
			return client.IgnoreNotFound(err)
		}

		latest.Status = *status.DeepCopy()
		return r.Status().Update(ctx, latest)
	})
}

// getOrRetrieveManifest returns a cached manifest or fetches it from the registry.
func (r *ReleaseReconciler) getOrRetrieveManifest(ctx context.Context, release *lifecyclev1alpha1.Release) (*resolver.ResolvedManifest, error) {
	logger := log.FromContext(ctx)
	cache := &releasecache.ManifestCache{Client: r.Client}

	manifest, err := cache.Get(ctx, release.Namespace, release.Spec.Version)
	if err != nil {
		logger.Error(err, "Failed to get cached manifest, will fetch from registry")
	}
	if manifest != nil {
		logger.Info("Using cached release manifest", "version", release.Spec.Version)
		return manifest, nil
	}

	manifest, err = r.RetrieveManifest(ctx, release.Spec.Registry, release.Spec.Version)
	if err != nil {
		return nil, err
	}

	if err := cache.Set(ctx, release.Namespace, release.Spec.Version, manifest); err != nil {
		logger.Error(err, "Failed to cache manifest, continuing without caching")
	}

	return manifest, nil
}

// parseDrainOpts determines which node groups should be drained during the upgrade.
func (r *ReleaseReconciler) parseDrainOpts(ctx context.Context, release *lifecyclev1alpha1.Release) (*upgrade.DrainOpts, error) {
	if release.Spec.DisableDrain {
		return &upgrade.DrainOpts{ControlPlane: false, Worker: false}, nil
	}

	if release.Spec.DrainEveryNode {
		// Asked for: a role with a single node is drained as well. The webhook refuses it together with disableDrain.
		return &upgrade.DrainOpts{ControlPlane: true, Worker: true}, nil
	}

	nodeList := &corev1.NodeList{}
	if err := r.List(ctx, nodeList); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}

	var controlPlaneCounter, workerCounter int
	for _, node := range nodeList.Items {
		if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; isControlPlane {
			controlPlaneCounter++
		} else {
			workerCounter++
		}
	}

	switch {
	case controlPlaneCounter > 1 && workerCounter <= 1:
		return &upgrade.DrainOpts{ControlPlane: true, Worker: false}, nil
	case controlPlaneCounter == 1 && workerCounter > 1:
		return &upgrade.DrainOpts{ControlPlane: false, Worker: true}, nil
	case controlPlaneCounter <= 1 && workerCounter <= 1:
		return &upgrade.DrainOpts{ControlPlane: false, Worker: false}, nil
	default:
		return &upgrade.DrainOpts{ControlPlane: true, Worker: true}, nil
	}
}

func (r *ReleaseReconciler) parseUpgradeConfig(ctx context.Context, manifest *resolver.ResolvedManifest, release *lifecyclev1alpha1.Release) (config *upgrade.Config, err error) {
	// Release field validation is done post self-upgrade, ensuring that the only fields that
	// are marked as invalid are the one's that are not part of the new LCM CRD.
	if err := r.validateKnownFields(ctx, release); err != nil {
		return nil, err
	}

	opts, err := r.parseDrainOpts(ctx, release)
	if err != nil {
		return nil, fmt.Errorf("parsing drain options: %w", err)
	}

	// The webhook refuses a control plane concurrency that etcd does not survive. The number of control plane
	// nodes may have changed since: what is used never exceeds what is safe now.
	controlPlaneConcurrency, err := r.safeControlPlaneConcurrency(ctx, release)
	if err != nil {
		return nil, err
	}

	runtimeCharts := runtimeHelmChartConfigs(release)

	if err := r.handleSUCOwner(ctx, manifest, runtimeCharts); err != nil {
		return nil, fmt.Errorf("checking whether Rancher manages SUC: %w", err)
	}

	config, err = upgrade.NewConfig(manifest,
		release.Spec.Version,
		types.NamespacedName{Name: release.Name, Namespace: release.Namespace},
		&upgrade.RuntimeConfig{
			DrainOpts:               opts,
			HelmCharts:              runtimeCharts,
			WorkerConcurrency:       int64(ptr.Deref(release.Spec.WorkerConcurrency, 0)),
			UpgradeStrategy:         release.Spec.UpgradeStrategy,
			DrainTimeout:            ptr.Deref(release.Spec.DrainTimeout, metav1.Duration{}).Duration,
			ControlPlaneConcurrency: controlPlaneConcurrency,
			RetryRequest:            release.Annotations[lifecyclev1alpha1.RetryRequestedAnnotation],
		})
	if err != nil {
		return nil, err
	}
	config.OnePass = r.OnePassUpgrade
	config.KubernetesNodeTimeout = ptr.Deref(release.Spec.KubernetesNodeTimeout, metav1.Duration{}).Duration
	config.AgentHandoff, config.AgentHandoffTimeout = r.AgentHandoff, r.AgentHandoffTimeout
	config.ReleaseManifest = plan.ReleaseManifestURI(release.Spec.Registry, release.Spec.Version)
	config.OSTrial, config.OSTrialTimeout, config.OSTrialStable, config.OSTrialHealth =
		r.OSUpgrade.Trial, r.OSUpgrade.TrialTimeout, r.OSUpgrade.TrialStable, r.OSUpgrade.TrialHealth

	return config, nil
}

// safeControlPlaneConcurrency returns the control plane concurrency that the Release asks for, lowered to what
// etcd survives with the control plane nodes that the cluster has now.
func (r *ReleaseReconciler) safeControlPlaneConcurrency(ctx context.Context, release *lifecyclev1alpha1.Release) (int64, error) {
	wanted := int64(ptr.Deref(release.Spec.ControlPlaneConcurrency, 1))
	if wanted <= 1 {
		return 1, nil
	}

	nodeList := &corev1.NodeList{}
	if err := r.List(ctx, nodeList); err != nil {
		return 0, fmt.Errorf("listing nodes: %w", err)
	}

	controlPlanes := 0
	for _, node := range nodeList.Items {
		if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; isControlPlane {
			controlPlanes++
		}
	}

	safe := plan.MaxControlPlaneConcurrency(controlPlanes)
	if wanted > safe {
		log.FromContext(ctx).Info("Control plane concurrency lowered to what etcd survives",
			"requested", wanted, "used", safe, "controlPlaneNodes", controlPlanes)
		return safe, nil
	}

	return wanted, nil
}

const (
	sucChartName        = "system-upgrade-controller"
	rancherName         = "rancher"
	rancherNamespace    = "cattle-system"
	rancherClusterAgent = "cattle-cluster-agent"

	// helmChartUnmanagedAnnotation makes the Helm Controller ignore a HelmChart resource: it neither applies
	// nor uninstalls the chart. See AnnotationUnmanaged in github.com/k3s-io/helm-controller/pkg/controllers/chart.
	helmChartUnmanagedAnnotation = "helmcharts.helm.cattle.io/unmanaged"
	// sucOwnerAnnotation records on the SUC HelmChart resource that LCM handed the chart over, and to whom.
	sucOwnerAnnotation = "lifecycle.suse.com/suc-owner"
	sucOwnerRancher    = "rancher"
)

// handleSUCOwner determines which is the owner of the system-upgrade-controller. If Rancher is deployed, or the
// cluster is managed by a Rancher deployed elsewhere, then SUC is dropped from the standard upgrade and
// configuration approach and all management is left to Rancher. If Rancher is missing, then all management
// is left to LCM. The SUC HelmChart resource follows the owner, see setSUCHelmChartOwner.
func (r *ReleaseReconciler) handleSUCOwner(ctx context.Context, manifest *resolver.ResolvedManifest,
	runtimeCharts map[string]upgrade.RuntimeHelmChartConfig) error {
	if manifest == nil || manifest.CorePlatform == nil {
		return nil
	}

	rancherOwned, err := r.rancherOwnsSUC(ctx)
	if err != nil {
		return err
	}

	if err = r.setSUCHelmChartOwner(ctx, rancherOwned); err != nil {
		return err
	}

	if !rancherOwned {
		return nil
	}

	delete(runtimeCharts, sucChartName)

	helmConfs := []*api.Helm{manifest.CorePlatform.Components.Helm}
	if s := manifest.SolutionExtension; s != nil && s.Components.Helm != nil {
		helmConfs = append(helmConfs, s.Components.Helm)
	}

	for _, h := range helmConfs {
		if h == nil {
			continue
		}

		h.Charts = slices.DeleteFunc(h.Charts, func(c *api.HelmChart) bool { return c.Chart == sucChartName })
		for _, c := range h.Charts {
			if c.Chart == rancherName {
				c.PriorityUpgrade = true
			}
		}
	}

	return nil
}

// setSUCHelmChartOwner takes the SUC HelmChart resource, if there is one, away from the Helm Controller when
// Rancher owns SUC, and gives it back when Rancher is gone.
//
// Dropping SUC from the charts that LCM upgrades is not enough to leave it alone: the HelmChart resource that
// installed Elemental's SUC still names Elemental's chart version, and the Helm Controller runs "helm upgrade"
// to that version again whenever it recreates the chart's job. It recreates the jobs of all charts when its
// job template changes, which an RKE2 upgrade does by shipping another klipper-helm image. In the middle of a
// Kubernetes upgrade that replaces Rancher's SUC with Elemental's.
//
// The resource is marked as unmanaged instead of being deleted, because deleting it makes the Helm Controller
// uninstall the Helm release, which by now holds Rancher's SUC. Only a resource that LCM marked is given back.
func (r *ReleaseReconciler) setSUCHelmChartOwner(ctx context.Context, rancherOwned bool) error {
	helmChart := &helmv1.HelmChart{}
	err := r.Get(ctx, types.NamespacedName{Namespace: reconcilers.HelmChartNamespace, Name: sucChartName}, helmChart)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("retrieving %s helm chart: %w", sucChartName, err)
	}

	annotations := helmChart.GetAnnotations()
	_, unmanaged := annotations[helmChartUnmanagedAnnotation]
	handedOver := annotations[sucOwnerAnnotation] == sucOwnerRancher

	patch := client.MergeFrom(helmChart.DeepCopy())

	switch {
	case rancherOwned && !unmanaged:
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[helmChartUnmanagedAnnotation] = "true"
		annotations[sucOwnerAnnotation] = sucOwnerRancher
		log.FromContext(ctx).Info("Rancher manages the system-upgrade-controller, releasing its HelmChart resource")
	case !rancherOwned && handedOver:
		delete(annotations, helmChartUnmanagedAnnotation)
		delete(annotations, sucOwnerAnnotation)
		log.FromContext(ctx).Info("Rancher is gone, taking the system-upgrade-controller HelmChart resource back")
	default:
		return nil
	}

	helmChart.SetAnnotations(annotations)
	if err = r.Patch(ctx, helmChart, patch); err != nil {
		return fmt.Errorf("updating %s helm chart: %w", sucChartName, err)
	}

	return nil
}

// rancherOwnsSUC reports whether Rancher manages the system-upgrade-controller of this cluster. That is the case
// when Rancher itself is deployed in the supported "cattle-system" namespace, and when the cluster is managed by a
// Rancher that runs elsewhere (an imported or provisioned cluster), which is recognised by the cluster agent
// that Rancher deploys. In both cases Rancher installs and upgrades its own system-upgrade-controller chart
// in the same Helm release that Elemental uses.
func (r *ReleaseReconciler) rancherOwnsSUC(ctx context.Context) (bool, error) {
	agent := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Namespace: rancherNamespace, Name: rancherClusterAgent}, agent)
	if err == nil {
		return true, nil
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("retrieving %s deployment: %w", rancherClusterAgent, err)
	}

	helmChart := &helmv1.HelmChart{}
	err = r.Get(ctx, types.NamespacedName{Namespace: reconcilers.HelmChartNamespace, Name: rancherName}, helmChart)
	switch {
	case err == nil:
		// When Rancher is not deployed in the supported "cattle-system" namespace, SUC is kept.
		return helmChart.Spec.TargetNamespace == rancherNamespace, nil
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("retrieving %s helm chart: %w", rancherName, err)
	}

	// No HelmChart found for Rancher, check for a Helm release in the supported "cattle-system" namespace.
	if _, err := r.HelmClient.RetrieveNamespacedRelease(rancherNamespace, rancherName); err != nil {
		// No Helm release in "cattle-system", hence Rancher is not deployed there and SUC is kept.
		if errors.Is(err, helm.ErrReleaseNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("retrieving %s helm release: %w", rancherName, err)
	}

	return true, nil
}

// validateKnownFields reports whether there are Release fields that this LCM version does not support.
func (r *ReleaseReconciler) validateKnownFields(ctx context.Context, release *lifecyclev1alpha1.Release) error {
	// Unknown fields are dropped when the Release resource is decoded, so read the stored object as
	// unstructured instead.
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(lifecyclev1alpha1.GroupVersion.WithKind("Release"))
	if err := r.Get(ctx, client.ObjectKeyFromObject(release), u); err != nil {
		return fmt.Errorf("fetching release: %w", err)
	}

	if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(u.Object, &lifecyclev1alpha1.Release{}, true); err != nil {
		return upgrade.ConfigError("Release contains fields not supported by this LCM version: " + err.Error())
	}

	return nil
}

// removeOrphanProbePlans deletes the node probe plans (plan.IsNodeProbe) whose Release no longer exists.
//
// The probe plans are made for a Release (the operating system phase, and the checks of a first Release that read
// the release the nodes were installed from) and labelled with its name, in the namespace of the upgrade controller.
// A Release lives in another namespace, so the plans can not carry an owner reference to it, and a finalizer would
// make the deletion of a Release depend on the admission webhook (which refuses an update while an upgrade is in
// progress) and on the controller being installed. So the plans are removed when the controller sees that their
// Release is gone: on the reconcile of the deleted Release, on any later reconcile, and when such a plan shows up
// (mapPlanToRelease). The probe changes nothing on a node; its plan only stayed behind (L50, finding 6). Other plans
// of a deleted Release are left as before: one may be at work on a node.
func (r *ReleaseReconciler) removeOrphanProbePlans(ctx context.Context) error {
	releases := &lifecyclev1alpha1.ReleaseList{}
	if err := r.List(ctx, releases); err != nil {
		return fmt.Errorf("listing releases: %w", err)
	}
	alive := map[string]bool{}
	for i := range releases.Items {
		if releases.Items[i].DeletionTimestamp.IsZero() {
			alive[releases.Items[i].Name] = true
		}
	}

	plans := &upgradecattlev1.PlanList{}
	if err := r.List(ctx, plans, client.InNamespace(plan.Namespace), client.HasLabels{lifecyclev1alpha1.ReleaseNameLabel}); err != nil {
		return fmt.Errorf("listing node probe plans: %w", err)
	}

	var errs []error
	for i := range plans.Items {
		p := &plans.Items[i]
		owner := p.Labels[lifecyclev1alpha1.ReleaseNameLabel]
		if !plan.IsNodeProbe(p.Name) || owner == "" || alive[owner] {
			continue
		}
		log.FromContext(ctx).Info("Deleting the node probe plan of a deleted Release", "plan", p.Name, "release", owner)
		if err := r.Delete(ctx, p); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("deleting plan %s: %w", p.Name, err))
		}
	}

	return errors.Join(errs...)
}

// cleanupOldVersionPlans deletes SUC Plans from a previous version.
func (r *ReleaseReconciler) cleanupOldVersionPlans(ctx context.Context, releaseName, oldVersion string) error {
	logger := log.FromContext(ctx)
	logger.Info("Cleaning up old version plans",
		"release", releaseName,
		"oldVersion", oldVersion)

	planList := &upgradecattlev1.PlanList{}
	if err := r.List(ctx, planList,
		client.InNamespace(plan.Namespace),
		client.MatchingLabels{
			lifecyclev1alpha1.ReleaseNameLabel:    releaseName,
			lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(oldVersion),
		},
	); err != nil {
		return fmt.Errorf("listing old plans: %w", err)
	}

	var deleteErrs []error
	for _, p := range planList.Items {
		logger.Info("Deleting old plan", "name", p.Name)
		if err := r.Delete(ctx, &p); err != nil {
			deleteErrs = append(deleteErrs, fmt.Errorf("deleting plan %s: %w", p.Name, err))
		}
	}

	return errors.Join(deleteErrs...)
}

// settleSupersededPlans looks at the SUC Plans of the given Release that belong to another version than the target.
//
// A plan that is at work on a node is left alone and reported in the returned message: the upgrade to the target
// version must wait for it, because its node is cordoned, and a second plan beside it could take another control plane
// node out at the same time. A plan that is not at work (completed, never started, or failed with no job left
// running) is deleted, so that it does not start on another node while the target version is applied.
func (r *ReleaseReconciler) settleSupersededPlans(ctx context.Context, releaseName, targetVersion string) (string, error) {
	planList := &upgradecattlev1.PlanList{}
	if err := r.List(ctx, planList,
		client.InNamespace(plan.Namespace),
		client.MatchingLabels{lifecyclev1alpha1.ReleaseNameLabel: releaseName},
	); err != nil {
		return "", fmt.Errorf("listing plans: %w", err)
	}

	target := lifecyclev1alpha1.SanitizeVersion(targetVersion)

	var busy []string
	var idle []*upgradecattlev1.Plan
	for i := range planList.Items {
		p := &planList.Items[i]
		if p.Labels[lifecyclev1alpha1.ReleaseVersionLabel] == target {
			continue
		}

		applying, err := r.planAtWork(ctx, p)
		if err != nil {
			return "", err
		}

		if applying {
			busy = append(busy, fmt.Sprintf("%s on %s", p.Name, strings.Join(p.Status.Applying, ", ")))
		} else {
			idle = append(idle, p)
		}
	}

	var deleteErrs []error
	for _, p := range idle {
		log.FromContext(ctx).Info("Deleting plan of another version", "name", p.Name,
			"version", p.Labels[lifecyclev1alpha1.ReleaseVersionLabel])
		if err := r.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
			deleteErrs = append(deleteErrs, fmt.Errorf("deleting plan %s: %w", p.Name, err))
		}
	}
	if err := errors.Join(deleteErrs...); err != nil {
		return "", err
	}

	if len(busy) == 0 {
		return "", nil
	}

	slices.Sort(busy)
	return "Waiting for plans of another version to finish on their nodes: " + strings.Join(busy, "; "), nil
}

// planAtWork reports whether SUC is applying the given plan on a node at the moment.
func (r *ReleaseReconciler) planAtWork(ctx context.Context, p *upgradecattlev1.Plan) (bool, error) {
	if len(p.Status.Applying) == 0 {
		return false, nil
	}

	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(p.Namespace), client.MatchingLabels{upgradeapi.LabelPlan: p.Name}); err != nil {
		return false, fmt.Errorf("listing jobs of plan %s: %w", p.Name, err)
	}

	for i := range jobs.Items {
		finished := false
		for _, cond := range jobs.Items[i].Status.Conditions {
			if (cond.Type == batchv1.JobFailed || cond.Type == batchv1.JobComplete) && cond.Status == corev1.ConditionTrue {
				finished = true
			}
		}
		if !finished {
			return true, nil
		}
	}

	// SUC keeps the node of a failed job in the list of nodes that the plan is applied on and starts no other
	// job for it. Such a plan does nothing any more.
	for _, cond := range p.Status.Conditions {
		if cond.Type == string(upgradecattlev1.PlanComplete) && cond.Status == corev1.ConditionFalse && cond.Reason == "JobFailed" {
			return false, nil
		}
	}

	// No job is running and none has failed: SUC is about to create the job, or to record its result.
	return true, nil
}

// mapPlanToRelease maps SUC Plan events to Release reconcile requests.
// Uses the release name label on the Plan to find the corresponding Release.
func (r *ReleaseReconciler) mapPlanToRelease(ctx context.Context, obj client.Object) []ctrl.Request {
	releaseName := obj.GetLabels()[lifecyclev1alpha1.ReleaseNameLabel]
	if releaseName == "" {
		return nil
	}

	// Release resources are cluster-scoped, so reconcile requests do not include
	// a namespace to use with Get. Since the Release webhook ensures there is only
	// one Release per cluster, it is safe to use List to retrieve the active Release.
	releaseList := &lifecyclev1alpha1.ReleaseList{}
	if err := r.List(ctx, releaseList); err != nil {
		return nil
	}

	for _, rel := range releaseList.Items {
		if rel.Name == releaseName {
			return []ctrl.Request{{
				NamespacedName: client.ObjectKeyFromObject(&rel),
			}}
		}
	}

	// A node probe plan whose Release is gone (deleted while the controller did not run): a request for the missing
	// Release finds nothing, and the reconcile of a deleted Release removes such plans (removeOrphanProbePlans).
	if plan.IsNodeProbe(obj.GetName()) {
		return []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: releaseName}}}
	}

	return nil
}

// mapHelmChartToRelease maps HelmChart events to Release reconcile requests.
// Uses the release name label on the HelmChart to find the corresponding Release.
func (r *ReleaseReconciler) mapHelmChartToRelease(ctx context.Context, obj client.Object) []ctrl.Request {
	// Only watch HelmCharts in the namespace where we create them
	if obj.GetNamespace() != reconcilers.HelmChartNamespace {
		return nil
	}

	releaseName := obj.GetLabels()[lifecyclev1alpha1.ReleaseNameLabel]
	if releaseName == "" {
		return nil
	}

	// Release resources are cluster-scoped, so reconcile requests do not include
	// a namespace to use with Get. Since the Release webhook ensures there is only
	// one Release per cluster, it is safe to use List to retrieve the active Release.
	releaseList := &lifecyclev1alpha1.ReleaseList{}
	if err := r.List(ctx, releaseList); err != nil {
		return nil
	}

	for _, rel := range releaseList.Items {
		if rel.Name == releaseName {
			return []ctrl.Request{{
				NamespacedName: client.ObjectKeyFromObject(&rel),
			}}
		}
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&lifecyclev1alpha1.Release{}).
		// Ensure we reconcile on any event change relating to SUC Plans created by the controller
		Watches(&upgradecattlev1.Plan{}, handler.EnqueueRequestsFromMapFunc(r.mapPlanToRelease)).
		// A node that joins or leaves; not its updates, which are its heartbeats.
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapNodeToRelease), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return true },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		// Ensure we reconcile on any event change relating to HelmCharts created/updated by the controller
		Watches(&helmv1.HelmChart{}, handler.EnqueueRequestsFromMapFunc(r.mapHelmChartToRelease)).
		Named("release").
		Complete(r)
}
