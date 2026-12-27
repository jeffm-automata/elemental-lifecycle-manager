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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// OSReconciler ensures that the operating system of the cluster nodes reflects the desired release state.
type OSReconciler struct {
	client.Client
	sucReconciler PlanReconciler

	// PackagedComponents takes the snapshot of the packaged components of the Kubernetes distribution that
	// the Kubernetes phase compares against. It is only used when nodes are upgraded in one pass, because the
	// Kubernetes version then changes during this phase. Optional.
	PackagedComponents KubernetesPackagedComponentsHandler

	// ProbeImage is the image of the Lifecycle Manager itself. When set, the nodes are asked which operating system
	// image they run before any of them is visited (see probeNodes), and a node that runs the image of the release
	// already gets no upgrade job. Empty: every node is visited, as before the probe existed.
	ProbeImage string
	// ProbeCommand starts the probe in ProbeImage. Empty means DefaultProbeCommand.
	ProbeCommand []string
	// ProbeTimeout is how long the answers of the nodes are waited for before the nodes that have not answered
	// are upgraded as before. Zero means DefaultProbeTimeout.
	ProbeTimeout time.Duration
	// PrePullConcurrency is the number of nodes that pull the OS image in advance at the same time. Zero keeps the
	// default of the plan (plan.OSPrePull). The pulls are not free: in the lab four nodes that unpacked the image at once
	// on shared storage slowed etcd on every node and coincided with losses of the Rancher agent's tunnel (R3FIX).
	PrePullConcurrency int64
	// PrePullWait is how long, at most, the control plane plan is held back and then kept to the control plane nodes
	// that have the OS image, so that no control plane node pulls it in its prepare step (see prePullScope); and how
	// long the worker plan waits for the pull on the worker nodes (holdWorkerForPrePull). It also makes the pre-pull
	// plan pull on the control plane nodes first. Zero does none of this: the pre-pull plan pulls on every node in its
	// own order and the first node may pull the image in its own prepare step, as before 0.3.1-e3p.18.
	PrePullWait time.Duration
	// Spread moves a replica of the Deployments it is given off a node that runs all of their ready replicas, and
	// holds the first plan back for a while until it has (see Spreader). Nil: nothing is moved or held.
	Spread *Spreader
	// CordonStep cordons together the nodes that one step of a plan takes, before the first of them is drained (see
	// StepCordoner). Nil: each node is cordoned by its own job, as before.
	CordonStep *StepCordoner
	// PodReader lists the pods of the probe. Nil means the client of the reconciler.
	PodReader client.Reader
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// ParsePrePullConcurrency reads a setting of OSReconciler.PrePullConcurrency (ELEMENTAL_PREPULL_CONCURRENCY): an empty
// value means the default (0), anything else must be a positive number.
func ParsePrePullConcurrency(value string) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("the pre-pull concurrency must be a positive number, not %q", value)
	}
	return n, nil
}

// DefaultPrePullWait is the longest time the control plane plan waits for the pull of the OS image in advance on the
// control plane nodes, unless ELEMENTAL_PREPULL_WAIT says otherwise. In lab run L23 (3 + 1 nodes, two pulls at a
// time) the last control plane node had the image 14.5 min after the pre-pull plan was created, while the node
// upgraded first pulled it as well. When the wait is over the plan is created anyway: a node that is still pulling
// then finishes that pull in its prepare step.
const DefaultPrePullWait = 15 * time.Minute

// ParsePrePullWait reads a setting of OSReconciler.PrePullWait (ELEMENTAL_PREPULL_WAIT): an empty value means
// DefaultPrePullWait, 0 switches the wait off, anything else must be a positive Go duration such as 15m.
func ParsePrePullWait(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultPrePullWait, nil
	}
	if value == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("the pre-pull wait must be 0 or a positive duration such as 15m, not %q", value)
	}
	return d, nil
}

// prePullStartedAnnotation holds the time at which the pre-pull plan was created.
const prePullStartedAnnotation = "lifecycle.suse.com/prepull-started-at"

// DefaultProbeTimeout is how long the nodes are given to say which operating system image they run.
const DefaultProbeTimeout = 3 * time.Minute

// DefaultProbeCommand starts the probe in the image of the Lifecycle Manager.
var DefaultProbeCommand = []string{"/manager", nodeprobe.Subcommand}

// probeStartedAnnotation holds the time at which the probe plan was created.
const probeStartedAnnotation = "lifecycle.suse.com/probe-started-at"

func NewOSReconciler(c client.Client, sucReconciler PlanReconciler) *OSReconciler {
	return &OSReconciler{Client: c, sucReconciler: sucReconciler}
}

func (r *OSReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// probeKey is where the answers of the nodes for a release version are kept beside the cached manifests.
func probeKey(releaseVersion string) string {
	return "node-probe-" + lifecyclev1alpha1.SanitizeVersion(releaseVersion)
}

// probeNodes finds out which nodes already run the operating system image of the release, without visiting them.
//
// Until now only the upgrade job knew: it runs in the operating system image of the release (a pull of more than a
// gigabyte) after the node has been cordoned, finds the node on the release and leaves. For the Release of the
// version that a cluster was created with that meant a cordon and an image pull on every node, for nothing.
//
// A plan that neither cordons nor drains runs the probe of internal/nodeprobe on every node. The answers are read
// from the pods and kept in the ConfigMap of the manifest cache, because the pods of a finished job are removed
// and this phase is reconciled again and again while the later phases run.
//
// It returns the names of the nodes that run the image of the release. While answers are missing and the timeout
// has not passed it returns a status to report instead; after the timeout a node that has not answered is treated
// as one that has to be upgraded, which is what happened to every node before.
func (r *OSReconciler) probeNodes(ctx context.Context, config *upgrade.Config, nodes []corev1.Node) (map[string]bool, *upgrade.PhaseStatus, error) {
	if r.ProbeImage == "" || len(nodes) == 0 {
		return nil, nil, nil
	}

	answers, err := r.storedAnswers(ctx, config.ReleaseNamespacedName.Namespace, config.ReleaseVersion)
	if err != nil {
		return nil, nil, err
	}

	onTarget := func() map[string]bool {
		out := map[string]bool{}
		for _, node := range nodes {
			if answer, ok := answers[node.Name]; ok && answer.Error == "" && answerIsFor(answer, &node) && nodeprobe.SameImage(answer.OSImage, config.OS.Image) {
				out[node.Name] = true
			}
		}
		return out
	}

	if len(unanswered(answers, nodes)) == 0 {
		return onTarget(), nil, nil
	}

	// Once the upgrade plans of this release exist the decision has been taken: a node that joins later is taken
	// by them, as before.
	cpPlan := &upgradecattlev1.Plan{}
	err = r.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: plan.OSPlanName(config.OS.Version, true)}, cpPlan)
	if err == nil {
		return onTarget(), nil, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, nil, fmt.Errorf("retrieving OS control-plane plan: %w", err)
	}

	answers, stillMissing, timedOut, err := r.AskNodes(ctx, config.ReleaseNamespacedName, config.ReleaseVersion, nodes)
	if err != nil {
		return nil, nil, err
	}

	if len(stillMissing) == 0 {
		return onTarget(), nil, nil
	}

	if !timedOut {
		return nil, &upgrade.PhaseStatus{
			State: lifecyclev1alpha1.UpgradeInProgress,
			Message: fmt.Sprintf("Asking the nodes which operating system image they run, before any of them is visited: %d of %d have answered",
				len(nodes)-len(stillMissing), len(nodes)),
		}, nil
	}

	log.FromContext(ctx).Info("Nodes did not say which operating system image they run, they are upgraded as usual",
		"nodes", strings.Join(stillMissing, ", "))

	return onTarget(), nil, nil
}

// storedAnswers returns the answers of the nodes for a release version that are kept beside the cached manifests.
// Answers that can not be read are asked for again.
func (r *OSReconciler) storedAnswers(ctx context.Context, namespace, releaseVersion string) (map[string]nodeprobe.Result, error) {
	return StoredProbeAnswers(ctx, r.Client, namespace, releaseVersion)
}

// unanswered returns the sorted names of the given nodes that have no answer. An answer that another node object of
// the same name gave (a replaced machine with the same host name) is no answer of this node.
func unanswered(answers map[string]nodeprobe.Result, nodes []corev1.Node) []string {
	var out []string
	for i := range nodes {
		if answer, ok := answers[nodes[i].Name]; !ok || !answerIsFor(answer, &nodes[i]) {
			out = append(out, nodes[i].Name)
		}
	}
	slices.Sort(out)
	return out
}

// AskNodes asks the given nodes, with the node probe plan of the release version, what they run: the operating
// system image and the release marker (internal/nodeprobe). It neither cordons nor drains a node and writes
// nothing on it. The plan is created when it does not exist; the answers are read from its pods and kept beside
// the cached manifests, so that the operating system phase and the checks before an upgrade share one probe.
//
// It returns every answer known so far, the nodes that have not answered, and whether the time given to the
// nodes (ProbeTimeout) has passed. Without ProbeImage nothing is asked: no answers, every node missing, timed out.
func (r *OSReconciler) AskNodes(ctx context.Context, releaseNN types.NamespacedName, releaseVersion string, nodes []corev1.Node) (map[string]nodeprobe.Result, []string, bool, error) {
	if r.ProbeImage == "" {
		return map[string]nodeprobe.Result{}, unanswered(nil, nodes), true, nil
	}

	answers, err := r.storedAnswers(ctx, releaseNN.Namespace, releaseVersion)
	if err != nil {
		return nil, nil, false, err
	}
	if missing := unanswered(answers, nodes); len(missing) == 0 {
		return answers, nil, false, nil
	}

	command := r.ProbeCommand
	if len(command) == 0 {
		command = DefaultProbeCommand
	}
	probe := plan.NodeProbe(releaseNN.Name, releaseVersion, r.ProbeImage, command)

	existing := &upgradecattlev1.Plan{}
	err = r.Get(ctx, client.ObjectKeyFromObject(probe), existing)
	switch {
	case apierrors.IsNotFound(err):
		probe.Annotations = map[string]string{probeStartedAnnotation: r.now().UTC().Format(time.RFC3339)}
		if err = r.Create(ctx, probe); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, nil, false, fmt.Errorf("creating plan %q: %w", probe.Name, err)
		}
		existing = probe
		log.FromContext(ctx).Info("Asking the nodes which operating system image they run", "plan", probe.Name)
	case err != nil:
		return nil, nil, false, fmt.Errorf("retrieving plan %q: %w", probe.Name, err)
	}

	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	pods := &corev1.PodList{}
	if err = reader.List(ctx, pods, client.InNamespace(plan.Namespace), client.MatchingLabels{upgradeapi.LabelPlan: probe.Name}); err != nil {
		return nil, nil, false, fmt.Errorf("listing the pods of plan %q: %w", probe.Name, err)
	}

	byName := map[string]*corev1.Node{}
	for i := range nodes {
		byName[nodes[i].Name] = &nodes[i]
	}
	changed := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, status := range pod.Status.ContainerStatuses {
			if status.State.Terminated == nil || pod.Spec.NodeName == "" {
				continue
			}
			// Only a node that has not answered is listened to: a pod of an earlier run of the plan may still be
			// there, and what it said about a node has been overtaken by the upgrade of that node.
			node := byName[pod.Spec.NodeName]
			if answer, known := answers[pod.Spec.NodeName]; known && (node == nil || answerIsFor(answer, node)) {
				continue
			}
			// A pod that is older than the node object ran on an earlier machine of the same name.
			if node != nil && pod.CreationTimestamp.Before(&node.CreationTimestamp) {
				continue
			}
			if answer, ok := nodeprobe.Parse(status.State.Terminated.Message); ok {
				if node != nil {
					answer.NodeUID = string(node.UID)
				}
				answers[pod.Spec.NodeName] = answer
				changed = true
			}
		}
	}

	if changed {
		data, _ := json.Marshal(answers)
		cache := &release.ManifestCache{Client: r.Client}
		if err = cache.SetValue(ctx, releaseNN.Namespace, probeKey(releaseVersion), string(data)); err != nil {
			return nil, nil, false, fmt.Errorf("keeping the answers of the nodes: %w", err)
		}
	}

	stillMissing := unanswered(answers, nodes)
	if len(stillMissing) == 0 {
		return answers, nil, false, nil
	}

	timeout := r.ProbeTimeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	started, _ := time.Parse(time.RFC3339, existing.Annotations[probeStartedAnnotation])
	timedOut := started.IsZero() || r.now().Sub(started) >= timeout

	return answers, stillMissing, timedOut, nil
}

func (r *OSReconciler) Phase() upgrade.Phase {
	return upgrade.PhaseOS
}

func (r *OSReconciler) Reconcile(ctx context.Context, config *upgrade.Config) (*upgrade.PhaseStatus, error) {
	if config == nil || config.OS == nil {
		return r.Phase().SkippedStatus(), nil
	}

	if config.ReplaceNodes() {
		// The replacement nodes must not be upgraded in place by a Plan of this or of an older release.
		if err := deleteReleasePlans(ctx, r.Client, config.ReleaseNamespacedName.Name, plan.IsOS); err != nil {
			return nil, fmt.Errorf("deleting OS upgrade plans: %w", err)
		}

		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeSkipped,
			Message: "Upgrade strategy Replace: the operating system comes with the node image of the release",
		}, nil
	}

	logger := log.FromContext(ctx)
	osConfig := config.OS
	logger.Info("Reconciling OS upgrade",
		"image", osConfig.Image,
		"version", osConfig.Version,
		"release", config.ReleaseNamespacedName.Name)

	// Ask the nodes what they run before any of them is visited: a node on the image of the release gets no job.
	current := &corev1.NodeList{}
	if err := r.List(ctx, current); err != nil {
		return nil, fmt.Errorf("listing cluster nodes: %w", err)
	}

	onTarget, waiting, err := r.probeNodes(ctx, config, current.Items)
	if err != nil {
		return nil, fmt.Errorf("asking the nodes for their operating system image: %w", err)
	}
	if waiting != nil {
		return waiting, nil
	}

	var exclude []string
	for _, node := range current.Items {
		if onTarget[node.Name] {
			exclude = append(exclude, cmp.Or(node.Labels[corev1.LabelHostname], node.Name))
		}
	}

	if len(exclude) == len(current.Items) && len(exclude) > 0 {
		// Nothing to do on any node. The plan that asked them has served its purpose.
		probe := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: plan.NodeProbeName(config.ReleaseVersion)}}
		if err := r.Delete(ctx, probe); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("deleting plan %q: %w", probe.Name, err)
		}

		// Nodes that this release upgraded are on its image as well, and that is not "already": the text of a
		// phase that visited every node read "no node was cordoned or visited" afterwards (RUN-D, finding 9).
		upgraded := r.upgradedByRelease(ctx, config, current.Items)
		message := fmt.Sprintf("All %d nodes already run the operating system of the release (%s): no node was cordoned or visited by an upgrade job",
			len(exclude), osConfig.Image)
		switch {
		case upgraded == len(exclude):
			message = fmt.Sprintf("All %d nodes run the operating system of the release (%s): each was upgraded to it by an upgrade job",
				len(exclude), osConfig.Image)
		case upgraded > 0:
			message = fmt.Sprintf("All %d nodes run the operating system of the release (%s): %d were upgraded to it by an upgrade job, %d ran it already and were not cordoned or visited",
				len(exclude), osConfig.Image, upgraded, len(exclude)-upgraded)
		}

		return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded, Message: message}, nil
	}

	// Let the nodes pull the OS image while they wait for their turn. The upgrade does not depend on the outcome.
	if err := r.ensurePrePull(ctx, config, exclude); err != nil {
		return nil, fmt.Errorf("pulling the OS image in advance: %w", err)
	}

	// prepare an ordered list of SUC Plans for the different node types of the cluster.
	plans, nodes, onePass, err := r.preparePlans(ctx, config, exclude)
	if err != nil {
		return nil, fmt.Errorf("preparing OS upgrade plans: %w", err)
	}

	if onePass && r.PackagedComponents != nil {
		// The nodes start the target Kubernetes version during this phase. The Kubernetes phase waits for the
		// packaged components to follow and needs their state from before the first node is upgraded for that.
		// An existing snapshot of this release is returned as it is.
		if _, err := r.PackagedComponents.GenerateSnapshot(ctx, config); err != nil {
			return nil, fmt.Errorf("generating Kubernetes packaged components snapshot: %w", err)
		}
	}

	// The operating system of a worker node does not depend on that of the control plane nodes, so the
	// worker plan does not have to wait for the control plane plan when the control plane stays available.
	// A worker node that also gets a new Kubernetes version in its pass must wait for all control plane nodes.
	//
	// One case is left out: a worker plan that takes every worker node of the cluster at once (the usual case is a
	// cluster with one worker). While that plan runs nothing but control plane nodes is schedulable, so it must not
	// run while a control plane node is cordoned or rebooting as well. The plans then run in sequence and the worker
	// plan waits until the control plane nodes are back, as it does with a single control plane node.
	// With a single control plane node nothing changes: the plans run in sequence already.
	highlyAvailable := hasHighlyAvailableControlPlane(nodes)
	lastWorker := highlyAvailable && len(plans) > 1 && takesEveryWorker(plans[len(plans)-1], nodes, exclude)
	concurrent := highlyAvailable && !onePass && !lastWorker

	// Replicas that should not all stop with one node are moved apart first; the moves overlap the pre-pull.
	spreadHold, err := r.Spread.HoldFirstPlan(ctx, plans[0])
	if err != nil {
		return nil, err
	}

	// The first plan (the control plane plan) is created once one of its nodes has the OS image, and takes only the
	// nodes that have it until all have it, or the wait is over.
	scope, err := r.prePullScope(ctx, config, plans[0], nodes)
	if err != nil {
		return nil, err
	}
	if scope.hold != nil {
		return scope.hold, nil
	}
	if scope.limitTo == nil {
		// The control plane nodes are done with the pre-pull (or it is not waited for): the worker nodes pull now.
		if err := r.prePullAllNodes(ctx, config); err != nil {
			return nil, err
		}
	}
	if spreadHold != nil {
		return spreadHold, nil
	}
	if err := r.applyScope(ctx, plans[0], scope.limitTo); err != nil {
		return nil, err
	}

	// reconcile each plan in the prepared list.
	var pending *upgrade.PhaseStatus
	for i, p := range plans {
		// A worker plan is created once its nodes have the OS image, or the wait is over: a worker node that pulled the
		// image in its prepare step while the pre-pull plan pulls on two other nodes would make three pulls at once.
		if i > 0 {
			hold, err := r.holdWorkerForPrePull(ctx, config, p, nodes)
			if err != nil {
				return nil, err
			}
			if hold != nil {
				if !concurrent {
					return hold, nil
				}
				pending = combinePlanStatus(pending, hold)
				continue
			}
		}

		// One pass: a worker node takes the Kubernetes version of the release with its reboot, which it may only do
		// when the control plane is on that version and serves. A completed control plane plan says that the jobs
		// have ended, not that every control plane node is back, so the worker plan is not created before they are.
		//
		// The same holds for a worker plan that takes every worker node at once (see lastWorker above).
		if (onePass || lastWorker) && i > 0 {
			hold, err := r.holdWorkerPlan(ctx, p, nodes)
			if err != nil {
				return nil, err
			}
			if hold != nil {
				return hold, nil
			}
		}

		// The nodes that one step of the plan takes are cordoned together first, so that a pod evicted from one of them
		// cannot be placed on another that its own job has not cordoned yet (lab run L62). This comes before the step
		// guard, so that a replica it moves out of the step cannot start on a node of the step either.
		cordonNote := r.CordonStep.CordonStep(ctx, p)

		// A plan that takes several nodes at a time does not take, in one step, every node that runs the ready
		// replicas of a Deployment (lab run L61: cluster DNS without a ready replica for 32 s).
		step := r.Spread.GuardStep(ctx, p)
		step.Note += cordonNote
		if step.Hold != nil {
			if !concurrent {
				return step.Hold, nil
			}
			pending = combinePlanStatus(pending, step.Hold)
			continue
		}

		result, err := r.sucReconciler.Reconcile(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("reconciling OS upgrade plan %q: %w", p.Name, err)
		}

		if i == 0 && scope.limitTo != nil && result.Status.State == lifecyclev1alpha1.PlanComplete {
			// The plan has upgraded the nodes it was limited to; the others are not pulled yet. It is not complete.
			result.Status = scope.waiting
		}
		result.Status = step.apply(p.Name, result.Status)

		if result.Status.State != lifecyclev1alpha1.PlanComplete {
			// With a single control plane node the plans are reconciled in sequence: return the current status
			// of the first plan that is not in a 'Complete' status, so that no other plan is started before it.
			if !concurrent {
				return result.Status, nil
			}

			pending = combinePlanStatus(pending, result.Status)
			continue
		}

		logger.Info("OS upgrade plan completed",
			"plan", p.Name,
			"namespace", p.Namespace,
			"applied_on", getNodeNamesFromList(result.Nodes),
		)
	}

	if pending != nil {
		return pending, nil
	}

	if r.ProbeImage != "" {
		// With the probe the plans do not have to stay for the machines that join later: such a machine is asked
		// what it runs, and only one that is behind gets plans again. A plan that stays cordons and drains every
		// new machine, also one that is on the release, to find out the same.
		if err := r.finish(ctx, config, nodes); err != nil {
			return nil, err
		}
	}

	return &upgrade.PhaseStatus{
		State:   lifecyclev1alpha1.UpgradeSucceeded,
		Message: "All nodes upgraded successfully",
	}, nil
}

// upgradedByRelease counts the given nodes that an upgrade job of this release brought to its image (finish records
// them as such). A node that said by itself that it runs the image is not counted.
func (r *OSReconciler) upgradedByRelease(ctx context.Context, config *upgrade.Config, nodes []corev1.Node) int {
	cache := &release.ManifestCache{Client: r.Client}
	stored, found, err := cache.GetValue(ctx, config.ReleaseNamespacedName.Namespace, probeKey(config.ReleaseVersion))
	if err != nil || !found {
		return 0
	}

	answers := map[string]nodeprobe.Result{}
	_ = json.Unmarshal([]byte(stored), &answers)

	count := 0
	for _, node := range nodes {
		if answers[node.Name].Source == sourceUpgraded {
			count++
		}
	}

	return count
}

// sourceUpgraded marks a node in the kept answers that was brought to the image of the release by an upgrade job.
const sourceUpgraded = "upgraded"

// ProbeKey is where the answers of the nodes for a release version are kept beside the cached manifests.
func ProbeKey(releaseVersion string) string {
	return probeKey(releaseVersion)
}

// finish records that the nodes run the operating system image of the release, which the completed plans
// have seen to, and removes the plans of the phase.
func (r *OSReconciler) finish(ctx context.Context, config *upgrade.Config, nodes []corev1.Node) error {
	cache := &release.ManifestCache{Client: r.Client}
	namespace, key := config.ReleaseNamespacedName.Namespace, probeKey(config.ReleaseVersion)

	answers := map[string]nodeprobe.Result{}
	if stored, found, err := cache.GetValue(ctx, namespace, key); err != nil {
		return fmt.Errorf("reading the answers of the nodes: %w", err)
	} else if found {
		_ = json.Unmarshal([]byte(stored), &answers)
	}

	changed := false
	for _, node := range nodes {
		if answer, ok := answers[node.Name]; !ok || answer.Error != "" || !nodeprobe.SameImage(answer.OSImage, config.OS.Image) {
			answers[node.Name] = nodeprobe.Result{OSImage: config.OS.Image, Source: sourceUpgraded}
			changed = true
		}
	}
	if changed {
		data, _ := json.Marshal(answers)
		if err := cache.SetValue(ctx, namespace, key, string(data)); err != nil {
			return fmt.Errorf("keeping the answers of the nodes: %w", err)
		}
	}

	for _, name := range []string{
		plan.OSPlanName(config.OS.Version, true), plan.OSPlanName(config.OS.Version, false),
		plan.OSPrePullName(config.OS.Version), plan.NodeProbeName(config.ReleaseVersion),
	} {
		p := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: name}}
		if err := r.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting plan %q: %w", name, err)
		}
	}

	return nil
}

// holdWorkerPlan returns the status to report instead of creating the given worker plan, or nil when the plan
// exists already or may be created: all control plane nodes are ready and schedulable.
//
// The Kubernetes version of the control plane nodes is not looked at here. A control plane node that was not
// brought to the version of the release in its pass (its operating system was on the target already, so it was not
// rebooted) is left to the Kubernetes phase, and the prepare step of the worker plan then stages nothing either.
func (r *OSReconciler) holdWorkerPlan(ctx context.Context, wkPlan *upgradecattlev1.Plan, nodes []corev1.Node) (*upgrade.PhaseStatus, error) {
	err := r.Get(ctx, client.ObjectKeyFromObject(wkPlan), &upgradecattlev1.Plan{})
	if err == nil {
		// SUC applies a plan that exists whatever is reported here, so its status is what has to be shown.
		return nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("retrieving worker plan %q: %w", wkPlan.Name, err)
	}

	var out []string
	for i := range nodes {
		node := &nodes[i]
		if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; !isControlPlane {
			continue
		}
		if !isNodeReady(node) || node.Spec.Unschedulable {
			out = append(out, node.Name)
		}
	}

	if len(out) == 0 {
		return nil, nil
	}

	return &upgrade.PhaseStatus{
		State: lifecyclev1alpha1.UpgradeInProgress,
		Message: fmt.Sprintf("Control plane nodes upgraded, waiting for them to be ready and schedulable before worker nodes are upgraded: %s",
			strings.Join(out, ", ")),
	}, nil
}

// prePullWorkersStartedAnnotation holds the time at which the pre-pull plan was widened from the control plane nodes to
// every node (prePullAllNodes). The wait of the worker plan is counted from it.
const prePullWorkersStartedAnnotation = "lifecycle.suse.com/prepull-workers-started-at"

// firstPlanScope says how the first OS plan (the control plane plan) is reconciled with regard to the pre-pull.
type firstPlanScope struct {
	// hold is the status to report instead of creating the plan; nil when the plan may be created.
	hold *upgrade.PhaseStatus
	// limitTo names, by hostname, the only nodes the plan may take: the control plane nodes that have the OS image.
	// Nil: the plan takes all of its nodes.
	limitTo []string
	// waiting is reported instead of "complete" while the plan is limited and has upgraded the nodes it may take.
	waiting *upgrade.PhaseStatus
}

// prePullScope decides whether the first OS plan (the control plane plan) is held back, limited to some nodes, or
// reconciled as it is.
//
// The system-upgrade-controller takes the nodes of a plan in an order of its own: a hash of the node, the plan and
// its version. The pre-pull plan and the control plane plan are different plans, so the node that is upgraded first
// is often one that the pre-pull plan has not visited yet. In lab run L23 that node then spent about 11.5 min of
// its prepare step pulling the OS image itself, while the pre-pull plan pulled it on two other nodes: three pulls
// from the registry at once, where the pre-pull concurrency was meant to allow two.
//
// 0.3.1-e3p.18 held the plan until every control plane node had the image, because the order of the plan is not known
// before it exists. In lab run L26 (3 + 1 nodes, two pulls at a time) that took 776 s: two pulls one after the other.
// Now the pre-pull plan takes the control plane nodes first (ensurePrePull), and the control plane plan is created as
// soon as one of them has the image, limited to the control plane nodes that have it. The limit grows as the pre-pull
// goes on (applyScope); whichever node the system-upgrade-controller takes first has the image. The upgrade of a node
// takes longer than a pull, so the limit is normally gone before the plan runs out of nodes; if not, the plan waits.
//
// The plan is held while no control plane node has the image. The limit is dropped (the plan takes all of its nodes)
// when:
//   - every ready control plane node that the plan would upgrade has the image (the system-upgrade-controller labels a
//     node with the hash of a plan when its job there succeeded);
//   - PrePullWait is zero, or PrePullWait has passed since the pre-pull plan was created;
//   - there is no pre-pull plan (someone removed it), or it does not say when it was created;
//   - a job of the pre-pull plan has failed: the prepare step of the upgrade job pulls the image, as without a pre-pull.
//
// A node that is not ready is not waited for: it can not pull, and the plan deals with it once the limit is dropped.
// A plan that exists without a limit (created so, or by an older Lifecycle Manager) is never limited afterwards.
func (r *OSReconciler) prePullScope(ctx context.Context, config *upgrade.Config, first *upgradecattlev1.Plan, nodes []corev1.Node) (firstPlanScope, error) {
	none := firstPlanScope{}
	if first == nil {
		return none, nil
	}

	existing := &upgradecattlev1.Plan{}
	err := r.Get(ctx, client.ObjectKeyFromObject(first), existing)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return none, fmt.Errorf("retrieving plan %q: %w", first.Name, err)
	}
	if exists {
		if _, limited := plan.OnlyNodesOf(existing); !limited {
			// SUC applies a plan that exists: there is nothing left to hold back or limit.
			return none, nil
		}
	}

	if r.PrePullWait <= 0 {
		return none, nil
	}

	prePull := &upgradecattlev1.Plan{}
	err = r.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: plan.OSPrePullName(config.OS.Version)}, prePull)
	if apierrors.IsNotFound(err) {
		return none, nil
	}
	if err != nil {
		return none, fmt.Errorf("retrieving pre-pull plan: %w", err)
	}

	started := prePullStarted(prePull)
	if started.IsZero() || prePullJobFailed(prePull) {
		return none, nil
	}
	left := r.PrePullWait - r.now().Sub(started)
	if left <= 0 {
		log.FromContext(ctx).Info("The OS image has not been pulled in advance on every control plane node in time; upgrading anyway",
			"plan", first.Name, "waited", r.PrePullWait.String())
		return none, nil
	}

	have, missing, err := prePullState(prePull, first, nodes)
	if err != nil {
		return none, err
	}
	if len(missing) == 0 {
		return none, nil
	}

	message := func(text string) *upgrade.PhaseStatus {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeInProgress,
			Message: fmt.Sprintf("%s (at most %s more): %s", text, left.Round(time.Second), strings.Join(missing, ", ")),
		}
	}

	if len(have) == 0 {
		return firstPlanScope{hold: message("Waiting for the OS image to be pulled in advance on the control plane nodes before the first is upgraded")}, nil
	}

	return firstPlanScope{
		limitTo: have,
		waiting: message("Control plane nodes that had the OS image upgraded, waiting for it to be pulled in advance on the others before they are upgraded"),
	}, nil
}

// prePullState returns, by hostname and sorted, the ready nodes of the given upgrade plan that the pre-pull plan has
// pulled the OS image on, and those it has not (by node name). A node the pre-pull plan does not select at all, also
// once it is widened to every node, is in neither list.
func prePullState(prePull, upgradePlan *upgradecattlev1.Plan, nodes []corev1.Node) (have, missing []string, err error) {
	planNodes, err := metav1.LabelSelectorAsSelector(upgradePlan.Spec.NodeSelector)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing node selector of plan %q: %w", upgradePlan.Name, err)
	}
	widened := prePull.DeepCopy()
	plan.AllNodes(widened)
	prePullNodes, err := metav1.LabelSelectorAsSelector(widened.Spec.NodeSelector)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing node selector of plan %q: %w", prePull.Name, err)
	}

	for i := range nodes {
		node := &nodes[i]
		nodeLabels := labels.Set(node.Labels)
		if !planNodes.Matches(nodeLabels) || !prePullNodes.Matches(nodeLabels) || !isNodeReady(node) {
			continue
		}
		if prePull.Status.LatestHash == "" || node.Labels[upgradeapi.LabelPlanName(prePull.Name)] != prePull.Status.LatestHash {
			missing = append(missing, node.Name)
		} else {
			have = append(have, cmp.Or(node.Labels[corev1.LabelHostname], node.Name))
		}
	}
	slices.Sort(have)
	slices.Sort(missing)

	return have, missing, nil
}

// applyScope puts the limit of prePullScope on the first OS plan: on the desired plan when it does not exist yet, on
// the plan in the cluster when it does. The limit only grows (a node that had the image is not taken out again), and
// a plan without a limit never gets one.
func (r *OSReconciler) applyScope(ctx context.Context, first *upgradecattlev1.Plan, limitTo []string) error {
	if first == nil {
		return nil
	}

	existing := &upgradecattlev1.Plan{}
	err := r.Get(ctx, client.ObjectKeyFromObject(first), existing)
	if apierrors.IsNotFound(err) {
		if limitTo != nil {
			plan.OnlyNodes(first, limitTo)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("retrieving plan %q: %w", first.Name, err)
	}

	current, limited := plan.OnlyNodesOf(existing)
	if !limited {
		return nil
	}
	original := existing.DeepCopy()

	if limitTo == nil {
		plan.AnyNodes(existing)
	} else {
		grown := slices.Concat(current, limitTo)
		slices.Sort(grown)
		grown = slices.Compact(grown)
		if len(grown) == len(current) {
			return nil
		}
		plan.OnlyNodes(existing, grown)
	}

	// A merge patch, so that the status the system-upgrade-controller writes is not sent back.
	if err := r.Patch(ctx, existing, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("updating the nodes of plan %q: %w", first.Name, err)
	}
	if limitTo == nil {
		log.FromContext(ctx).Info("The control plane plan takes all of its nodes now", "plan", first.Name)
	} else {
		log.FromContext(ctx).Info("The control plane plan takes more nodes, they have the OS image now", "plan", first.Name, "nodes", strings.Join(limitTo, ", "))
	}

	return nil
}

// prePullAllNodes widens the pre-pull plan from the control plane nodes to every node, once the control plane nodes
// are done with it (or are not waited for any more), and notes the time: the wait of the worker plan counts from it.
func (r *OSReconciler) prePullAllNodes(ctx context.Context, config *upgrade.Config) error {
	prePull := &upgradecattlev1.Plan{}
	err := r.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: plan.OSPrePullName(config.OS.Version)}, prePull)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("retrieving pre-pull plan: %w", err)
	}

	original := prePull.DeepCopy()
	if !plan.AllNodes(prePull) {
		return nil
	}
	metav1.SetMetaDataAnnotation(&prePull.ObjectMeta, prePullWorkersStartedAnnotation, r.now().UTC().Format(time.RFC3339))
	if err := r.Patch(ctx, prePull, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("updating the nodes of plan %q: %w", prePull.Name, err)
	}
	log.FromContext(ctx).Info("Pulling the OS image in advance on the other nodes too", "plan", prePull.Name)

	return nil
}

// holdWorkerForPrePull returns the status to report instead of creating the given worker plan, or nil when the plan
// exists already or may be created: the pre-pull plan has finished on its ready nodes, or there is no pre-pull to wait
// for (see prePullScope for when), or PrePullWait has passed since the pre-pull plan was widened to the worker nodes.
//
// A worker plan that runs beside the control plane plan would otherwise start as soon as the control plane plan does,
// while the pre-pull plan still pulls on control plane nodes: its first node would pull the image in its prepare step,
// one pull more than the pre-pull concurrency.
func (r *OSReconciler) holdWorkerForPrePull(ctx context.Context, config *upgrade.Config, wkPlan *upgradecattlev1.Plan, nodes []corev1.Node) (*upgrade.PhaseStatus, error) {
	if r.PrePullWait <= 0 {
		return nil, nil
	}

	err := r.Get(ctx, client.ObjectKeyFromObject(wkPlan), &upgradecattlev1.Plan{})
	if err == nil {
		return nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("retrieving worker plan %q: %w", wkPlan.Name, err)
	}

	prePull := &upgradecattlev1.Plan{}
	err = r.Get(ctx, client.ObjectKey{Namespace: plan.Namespace, Name: plan.OSPrePullName(config.OS.Version)}, prePull)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("retrieving pre-pull plan: %w", err)
	}
	if prePullStarted(prePull).IsZero() || prePullJobFailed(prePull) {
		return nil, nil
	}

	_, missing, err := prePullState(prePull, wkPlan, nodes)
	if err != nil {
		return nil, err
	}
	if len(missing) == 0 {
		return nil, nil
	}

	if plan.IsControlPlaneFirst(prePull) {
		// The worker nodes have not had their turn yet; the wait of the control plane plan bounds this.
		return &upgrade.PhaseStatus{
			State: lifecyclev1alpha1.UpgradeInProgress,
			Message: fmt.Sprintf("Waiting for the OS image to be pulled in advance on the worker nodes, after the control plane nodes: %s",
				strings.Join(missing, ", ")),
		}, nil
	}

	started := prePullStarted(prePull)
	if value := prePull.Annotations[prePullWorkersStartedAnnotation]; value != "" {
		if t, err := time.Parse(time.RFC3339, value); err == nil {
			started = t
		}
	}
	left := r.PrePullWait - r.now().Sub(started)
	if left <= 0 {
		log.FromContext(ctx).Info("The OS image has not been pulled in advance on every worker node in time; upgrading anyway",
			"plan", wkPlan.Name, "waited", r.PrePullWait.String())
		return nil, nil
	}

	return &upgrade.PhaseStatus{
		State: lifecyclev1alpha1.UpgradeInProgress,
		Message: fmt.Sprintf("Waiting for the OS image to be pulled in advance on the worker nodes before they are upgraded (at most %s more): %s",
			left.Round(time.Second), strings.Join(missing, ", ")),
	}, nil
}

// prePullStarted returns when the pre-pull plan was created: the time the Lifecycle Manager wrote on it, or else the
// creation time of the object. Zero when neither is known.
func prePullStarted(p *upgradecattlev1.Plan) time.Time {
	if value := p.Annotations[prePullStartedAnnotation]; value != "" {
		if t, err := time.Parse(time.RFC3339, value); err == nil {
			return t
		}
	}
	return p.CreationTimestamp.Time
}

// prePullJobFailed reports whether the system-upgrade-controller recorded a failed job of the plan.
func prePullJobFailed(p *upgradecattlev1.Plan) bool {
	for _, cond := range p.Status.Conditions {
		if cond.Type == string(upgradecattlev1.PlanComplete) && cond.Status == corev1.ConditionFalse && cond.Reason == planReasonJobFailed {
			return true
		}
	}
	return false
}

// ensurePrePull makes sure that the SUC Plan which pulls the OS image on the nodes in advance exists.
//
// The Plan is created together with the first upgrade Plan and not again once the upgrade Plans exist, so that
// a Plan that someone removed stays removed. The control plane plan waits for it for a limited time
// (prePullScope); a node on which the pull in advance did not work pulls the image in the prepare step of its
// upgrade job, as it would without this Plan.
func (r *OSReconciler) ensurePrePull(ctx context.Context, config *upgrade.Config, exclude []string) error {
	osConfig := config.OS
	releaseName := config.ReleaseNamespacedName.Name

	cpPlan, err := plan.OSControlPlane(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, osConfig.DrainOpts.ControlPlane)
	if err != nil {
		return fmt.Errorf("generating OS control-plane plan: %w", err)
	}

	err = r.Get(ctx, client.ObjectKeyFromObject(cpPlan), &upgradecattlev1.Plan{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("retrieving plan %q: %w", cpPlan.Name, err)
	}

	// The Kubernetes upgrade follows the OS upgrade: its image can be pulled in the same pass.
	kubernetesImage := ""
	if config.Kubernetes != nil && config.Kubernetes.Version != "" {
		kubernetesImage = plan.KubernetesUpgradeImage(config.Kubernetes.Version)
	}

	prePull := plan.OSPrePull(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, kubernetesImage)
	if r.PrePullConcurrency > 0 {
		prePull.Spec.Concurrency = r.PrePullConcurrency
	}
	// A node that runs the image of the release has no use for it.
	plan.ExcludeNodes(prePull, exclude)
	if r.PrePullWait > 0 {
		// The control plane nodes pull first, so that the control plane plan can start early; the worker nodes are
		// added once the control plane nodes are done, or are not waited for any more (prePullAllNodes).
		plan.ControlPlaneFirst(prePull)
	}
	// The wait of the control plane plan for this plan is counted from here (prePullScope).
	metav1.SetMetaDataAnnotation(&prePull.ObjectMeta, prePullStartedAnnotation, r.now().UTC().Format(time.RFC3339))
	if err := r.Create(ctx, prePull); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating plan %q: %w", prePull.Name, err)
	}

	log.FromContext(ctx).Info("Pulling the OS image on all nodes in advance", "plan", prePull.Name, "image", osConfig.Image)

	return nil
}

// hasHighlyAvailableControlPlane reports whether the cluster has more than one control plane node.
//
// The control plane plan upgrades one node at a time, so the Kubernetes API of such a cluster stays
// available while a control plane node reboots. With a single control plane node the API is gone for the
// time of its reboot, and the drain of a worker node that needs the API at that moment would fail.
func hasHighlyAvailableControlPlane(nodes []corev1.Node) bool {
	var controlPlanes int
	for _, node := range nodes {
		if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; isControlPlane {
			controlPlanes++
		}
	}
	return controlPlanes > 1
}

// takesEveryWorker reports whether the given worker plan upgrades all worker nodes of the cluster at the same time:
// the nodes it selects (the workers that are not excluded, by hostname) are all the workers there are, and its
// concurrency covers them. A cluster without worker nodes has none to take.
//
// With 3 + 1 nodes and the plans side by side, the only worker and one of three control plane nodes were cordoned
// together for about 3.5 min (lab run L11c).
func takesEveryWorker(wkPlan *upgradecattlev1.Plan, nodes []corev1.Node, exclude []string) bool {
	var workers, selected int64
	for i := range nodes {
		node := &nodes[i]
		if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; isControlPlane {
			continue
		}
		workers++

		hostname := node.Labels[corev1.LabelHostname]
		if hostname == "" {
			hostname = node.Name
		}
		if !slices.Contains(exclude, hostname) {
			selected++
		}
	}

	return workers > 0 && selected == workers && wkPlan.Spec.Concurrency >= workers
}

// combinePlanStatus merges the status of a plan that has not completed into the status
// of the plans that have been looked at before it. A failed plan makes the combined status failed.
func combinePlanStatus(combined, status *upgrade.PhaseStatus) *upgrade.PhaseStatus {
	if combined == nil {
		return &upgrade.PhaseStatus{State: status.State, Message: status.Message}
	}

	if status.State == lifecyclev1alpha1.UpgradeFailed {
		combined.State = lifecyclev1alpha1.UpgradeFailed
	}
	combined.Message = fmt.Sprintf("%s; %s", combined.Message, status.Message)

	return combined
}

// preparePlans determines which types of SUC Plans does the cluster need and returns a list of ordered SUC plans ready for reconciliation,
// together with the nodes of the cluster. Control plane plans are always ordered before worker plans. With a single control plane node all
// control-plane nodes are upgraded before any worker upgrade operation starts, otherwise both node types are upgraded at the same time,
// unless the worker plan would take every worker node at once (see takesEveryWorker).
//
// With the one pass option, and as long as a node does not run the Kubernetes version of the release, the plans also bring
// the nodes to that version and the returned flag is set: the worker plan then has to wait for the control plane plan.
//
// exclude names, by hostname, the nodes that already run the operating system image of the release: no plan selects them.
func (r *OSReconciler) preparePlans(ctx context.Context, config *upgrade.Config, exclude []string) ([]*upgradecattlev1.Plan, []corev1.Node, bool, error) {
	osConfig := config.OS

	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes); err != nil {
		return nil, nil, false, fmt.Errorf("listing cluster nodes: %w", err)
	}

	releaseName := config.ReleaseNamespacedName.Name
	onePass := onePassRequired(config, allNodes.Items)

	var cpPlan, wkPlan *upgradecattlev1.Plan
	var err error
	if onePass {
		cpPlan, err = plan.OSControlPlaneOnePass(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, config.Kubernetes.Version, osConfig.DrainOpts.ControlPlane)
	} else {
		cpPlan, err = plan.OSControlPlane(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, osConfig.DrainOpts.ControlPlane)
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("generating OS control-plane plan: %w", err)
	}

	planList := []*upgradecattlev1.Plan{cpPlan}

	if onePass {
		wkPlan, err = plan.OSWorkerOnePass(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, config.Kubernetes.Version, osConfig.DrainOpts.Worker, osConfig.WorkerConcurrency)
	} else {
		wkPlan, err = plan.OSWorker(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, osConfig.DrainOpts.Worker, osConfig.WorkerConcurrency)
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("generating OS worker plan: %w", err)
	}

	rollout(config).Apply(cpPlan, true)
	rollout(config).Apply(wkPlan, false)
	osUpgrade(config).Apply(cpPlan)
	osUpgrade(config).Apply(wkPlan)
	plan.ExcludeNodes(cpPlan, exclude)
	plan.ExcludeNodes(wkPlan, exclude)

	// A worker plan that has been created stays part of the phase when the cluster has no worker nodes
	// at the moment, e.g. because the only worker failed its upgrade and is being replaced. The phase
	// must not report success while that plan has not completed.
	include, err := workerPlanRequired(ctx, r.Client, wkPlan, allNodes.Items)
	if err != nil {
		return nil, nil, false, err
	}

	if include {
		planList = append(planList, wkPlan)
	}

	return planList, allNodes.Items, onePass, nil
}

// rollout returns the rollout options of the upgrade, to be applied to every plan that upgrades nodes.
func rollout(config *upgrade.Config) plan.Rollout {
	return plan.Rollout{
		DrainTimeout:            config.DrainTimeout,
		ControlPlaneConcurrency: config.ControlPlaneConcurrency,
		RetryRequest:            config.RetryRequest,
		Handoff:                 config.AgentHandoff,
		HandoffTimeout:          config.AgentHandoffTimeout,
	}
}

// osUpgrade returns what the upgrade step of the OS plans is told besides the OS image: the release manifest (for the
// release marker of the new snapshot) and the trial boot settings.
func osUpgrade(config *upgrade.Config) plan.OSUpgrade {
	return plan.OSUpgrade{
		ReleaseManifest: config.ReleaseManifest,
		Trial:           config.OSTrial,
		TrialTimeout:    config.OSTrialTimeout,
		TrialStable:     config.OSTrialStable,
		TrialHealth:     config.OSTrialHealth,
	}
}

// onePassRequired reports whether the OS plans also have to bring the nodes to the Kubernetes version of the release.
//
// That is the case when the option is set and at least one node does not report that version. When all nodes report it,
// the release does not change the Kubernetes version, or the nodes have been upgraded already: the OS plans are then the
// same as without the option. A SUC Plan is not changed once it exists, so the decision only matters when a plan is created.
func onePassRequired(config *upgrade.Config, nodes []corev1.Node) bool {
	if !config.OnePass || config.ReplaceNodes() || config.Kubernetes == nil || config.Kubernetes.Version == "" {
		return false
	}

	for _, node := range nodes {
		if !kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, config.Kubernetes.Version) {
			return true
		}
	}

	return false
}

// deleteReleasePlans deletes the SUC Plans of the given Release, of any version, whose name is matched.
func deleteReleasePlans(ctx context.Context, c client.Client, releaseName string, match func(planName string) bool) error {
	planList := &upgradecattlev1.PlanList{}
	if err := c.List(ctx, planList,
		client.InNamespace(plan.Namespace),
		client.MatchingLabels{lifecyclev1alpha1.ReleaseNameLabel: releaseName},
	); err != nil {
		return fmt.Errorf("listing plans: %w", err)
	}

	var deleteErrs []error
	for _, p := range planList.Items {
		if !match(p.Name) {
			continue
		}

		log.FromContext(ctx).Info("Deleting plan, the nodes are replaced instead of upgraded in place", "name", p.Name)
		if err := c.Delete(ctx, &p); client.IgnoreNotFound(err) != nil {
			deleteErrs = append(deleteErrs, fmt.Errorf("deleting plan %s: %w", p.Name, err))
		}
	}

	return errors.Join(deleteErrs...)
}

// workerPlanRequired reports whether the given worker plan is part of an upgrade phase. That is the case
// if the cluster has worker nodes, or if the plan has already been created for worker nodes that are gone since.
func workerPlanRequired(ctx context.Context, c client.Client, wkPlan *upgradecattlev1.Plan, nodes []corev1.Node) (bool, error) {
	if !isControlPlaneOnlyCluster(nodes) {
		return true, nil
	}

	err := c.Get(ctx, client.ObjectKeyFromObject(wkPlan), &upgradecattlev1.Plan{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("retrieving worker plan %q: %w", wkPlan.Name, err)
	}

	return true, nil
}

// isControlPlaneOnlyCluster returns true if all nodes in the cluster are control plane nodes.
func isControlPlaneOnlyCluster(nodes []corev1.Node) bool {
	for _, node := range nodes {
		if _, isControlPlane := node.Labels[plan.ControlPlaneLabel]; !isControlPlane {
			return false
		}
	}
	return true
}

func getNodeNamesFromList(nodes []corev1.Node) []string {
	nodeNames := make([]string, len(nodes))
	for i := range nodes {
		nodeNames[i] = nodes[i].Name
	}

	return nodeNames
}
