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

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// PackagedComponentChartSnapshot represents a snapshot of the state
// of a single HelmChart that is a packaged component of a given Kubernetes distribution.
type PackagedComponentChartSnapshot struct {
	Name             string `json:"name"`
	Namespace        string `json:"namespace"`
	ChartURL         string `json:"chartURL"`
	ChartContentSHA  string `json:"chartContentSHA"`
	ChartVersion     string `json:"chartVersion"`
	ReleaseRevisions int    `json:"releaseRevisions"`
}

// PackagedComponentsSnapshot represents a snapshot of the state
// of all packaged components related to a Kubernetes distribution.
type PackagedComponentsSnapshot struct {
	// CreationTime is the time at which the snapshot was created.
	CreationTime time.Time
	// SourceKubernetesVersion is the Kubernetes version for which the snapshot was done.
	SourceKubernetesVersion string
	// Charts represents the charts package component state related to the given source
	// Kubernetes version.
	Charts []*PackagedComponentChartSnapshot
}

type KubernetesPackagedComponentsHandler interface {
	// GenerateSnapshot creates a snapshot of the packaged components for a specific Kubernetes distribution.
	// Returns the packaged components snapshot, or an error otherwise.
	GenerateSnapshot(ctx context.Context, config *upgrade.Config) (*PackagedComponentsSnapshot, error)
	// ReconcileAvailability compares the current packaged components against the given snapshot
	// and target Kubernetes version. If a component is new or changed, it waits until that
	// component becomes available.
	ReconcileAvailability(ctx context.Context, targetVersion string, snapshot *PackagedComponentsSnapshot) (*upgrade.PhaseStatus, error)
}

// KubernetesReconciler ensures that the Kubernetes distribution of the cluster nodes reflects the desired release state.
type KubernetesReconciler struct {
	client.Client
	sucReconciler             PlanReconciler
	packagedComponentsHandler KubernetesPackagedComponentsHandler

	// RemovePlansWhenDone removes the plans of the phase once every node runs the version. Without standing plans
	// a machine that joins later on that version is not cordoned and drained to find that out; one that joins on
	// an older version gets plans again at the next reconcile, which leave out the nodes that are done.
	RemovePlansWhenDone bool

	// Spread moves a replica of the Deployments it is given off a node that runs all of their ready replicas, and
	// holds the first plan back for a while until it has (see Spreader). Nil: nothing is moved or held.
	Spread *Spreader

	// CordonStep cordons together the nodes that one step of a plan takes, before the first of them is drained (see
	// StepCordoner). Nil: each node is cordoned by its own job, as before.
	CordonStep *StepCordoner

	// Ask asks the nodes what they run (OSReconciler.AskNodes). With the Replace strategy a node then counts as
	// replaced only when it also runs the operating system image of the release (ReplacedNodes). Nil: the nodes are
	// counted by their kubelet version only, which does not see a replacement that keeps the Kubernetes version.
	Ask NodeAsker

	// Now returns the current time, for the time limit of the phase (Config.KubernetesNodeTimeout). Nil: time.Now.
	Now func() time.Time
}

func NewKubernetesReconciler(
	c client.Client,
	sucReconciler PlanReconciler,
	packagedComponentsHandler KubernetesPackagedComponentsHandler,
) *KubernetesReconciler {
	return &KubernetesReconciler{
		Client:                    c,
		sucReconciler:             sucReconciler,
		packagedComponentsHandler: packagedComponentsHandler,
	}
}

func (r *KubernetesReconciler) Phase() upgrade.Phase {
	return upgrade.PhaseKubernetes
}

func (r *KubernetesReconciler) Reconcile(ctx context.Context, config *upgrade.Config) (*upgrade.PhaseStatus, error) {
	if config == nil || config.Kubernetes == nil {
		return r.Phase().SkippedStatus(), nil
	}

	logger := log.FromContext(ctx)
	k8sConfig := config.Kubernetes
	logger.Info("Reconciling Kubernetes upgrade",
		"image", k8sConfig.Image,
		"version", k8sConfig.Version,
		"release", config.ReleaseNamespacedName.Name)

	if config.ReplaceNodes() {
		// The nodes are replaced by somebody else, who owns the time that takes: no time limit (KubernetesNodeTimeout).
		return r.reconcileReplace(ctx, config)
	}

	var waiting []waitingNode
	status, err := r.reconcileInPlace(ctx, config, &waiting)
	if err != nil {
		return nil, err
	}
	return r.limitWaits(ctx, config, status, waiting)
}

// reconcileInPlace upgrades Kubernetes on the nodes in place. The nodes that the phase waits for when it returns In
// progress are added to waiting, for the time limit of the phase (limitWaits).
func (r *KubernetesReconciler) reconcileInPlace(ctx context.Context, config *upgrade.Config, waiting *[]waitingNode) (*upgrade.PhaseStatus, error) {
	logger := log.FromContext(ctx)
	k8sConfig := config.Kubernetes

	// Before doing any upgrades, generate a snapshot of the current Kubernetes related packaged component states.
	snapshot, err := r.packagedComponentsHandler.GenerateSnapshot(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("generating Kubernetes packaged components snapshot: %w", err)
	}

	// Prepare an ordered list of Kubernetes SUC Plans for the different node types of the cluster.
	plans, err := r.preparePlans(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("preparing Kubernetes upgrade plans: %w", err)
	}

	// Nodes that already run the target version need neither an upgrade job nor the
	// cordon and drain that precede it, so only reconcile the plans when there is work for them.
	required, nodes, err := r.plansRequired(ctx, plans, k8sConfig.Version)
	if err != nil {
		return nil, fmt.Errorf("determining whether Kubernetes upgrade plans are required: %w", err)
	}

	if !required {
		logger.Info("All nodes already run the target Kubernetes version, skipping upgrade plans",
			"version", k8sConfig.Version)
		plans = nil

		// Without plans there is no upgrade to wait for, but the phase still only succeeds for a healthy cluster.
		if !allNodesAtKubernetesVersion(nodes, k8sConfig.Version) {
			*waiting = nodesWaitedFor(nodes, k8sConfig.Version)
			return &upgrade.PhaseStatus{
				State: lifecyclev1alpha1.UpgradeInProgress,
				Message: fmt.Sprintf("All nodes already run Kubernetes %s, waiting for them to be ready and schedulable: %s",
					k8sConfig.Version, nodesNotUpgraded(nodes, k8sConfig.Version)),
			}, nil
		}
	}

	// Replicas that should not all stop with one node are moved apart before the first node is visited.
	if len(plans) > 0 {
		hold, err := r.Spread.HoldFirstPlan(ctx, plans[0])
		if err != nil {
			return nil, err
		}
		if hold != nil {
			return hold, nil
		}
	}

	// Reconcile each plan in the prepared list.
	for i, p := range plans {
		// A plan that takes several nodes at a time does not take, in one step, every node that runs the ready
		// replicas of a Deployment (see Spreader.GuardStep). Its nodes are cordoned together first (see StepCordoner).
		cordonNote := r.CordonStep.CordonStep(ctx, p)
		step := r.Spread.GuardStep(ctx, p)
		step.Note += cordonNote
		if step.Hold != nil {
			return step.Hold, nil
		}

		result, err := r.sucReconciler.Reconcile(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("reconciling Kubernetes upgrade plan %q: %w", p.Name, err)
		}
		result.Status = step.apply(p.Name, result.Status)

		// If the plan is not in a 'Complete' status, return its current status.
		// This ensures that we do not start any reconciliation of another plan before the
		// first plan in the list has completed.
		if result.Status.State != lifecyclev1alpha1.PlanComplete {
			if result.Status.State == lifecyclev1alpha1.UpgradeInProgress {
				*waiting, err = r.applyingNotReady(ctx, p)
				if err != nil {
					return nil, err
				}
			}
			return result.Status, nil
		}

		// Verify that the Kubernetes version of the nodes managed by this plan matches the target release version.
		// A completed worker plan whose nodes are gone has nothing to verify. The control plane plan is the first.
		planNodes := result.Nodes
		if config.OnePass {
			// The plan may leave out nodes that have the version already. They are verified all the same.
			planNodes, err = r.nodesOfKind(ctx, i == 0)
			if err != nil {
				return nil, fmt.Errorf("listing the nodes of plan %q: %w", p.Name, err)
			}
		}

		workersGone := i > 0 && len(planNodes) == 0
		if !workersGone && !allNodesAtKubernetesVersion(planNodes, k8sConfig.Version) {
			*waiting = nodesWaitedFor(planNodes, k8sConfig.Version)
			return &upgrade.PhaseStatus{
				State: lifecyclev1alpha1.UpgradeInProgress,
				Message: fmt.Sprintf("Plan %s completed, waiting for node upgrade verification: %s",
					p.Name, nodesNotUpgraded(planNodes, k8sConfig.Version)),
			}, nil
		}

		logger.Info("Kubernetes upgrade plan completed",
			"plan", p.Name,
			"namespace", p.Namespace,
			"applied_on", getNodeNamesFromList(planNodes),
		)
	}

	// Once Kubernetes has been upgraded on all node types, wait for the packaged components for this
	// Kubernetes distribution to become available. This ensures that both Kubernetes and its related packaged components
	// are running before the Kubernetes upgrade is marked as 'Succeeded'. It also avoids failures where the controller tries
	// to upgrade a chart that depends on a core Kubernetes packaged component before that component is ready.
	if status, err := r.packagedComponentsHandler.ReconcileAvailability(ctx, k8sConfig.Version, snapshot); err != nil {
		return nil, fmt.Errorf("ensuring Kubernetes packaged components availability: %w", err)
	} else if status.State != lifecyclev1alpha1.K8sPackagedComponentsAvailable {
		return status, nil
	}

	if r.RemovePlansWhenDone {
		for _, controlPlane := range []bool{true, false} {
			p := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: plan.KubernetesPlanName(k8sConfig.Version, controlPlane)}}
			if err := r.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("deleting plan %q: %w", p.Name, err)
			}
		}
	}

	return &upgrade.PhaseStatus{
		State:   lifecyclev1alpha1.UpgradeSucceeded,
		Message: "All nodes upgraded successfully",
	}, nil
}

// reconcileReplace handles the Kubernetes phase when the nodes are replaced by an external actor. No Plan is
// created and existing ones are deleted. The phase succeeds once every node is replaced (ReplacedNodes): its kubelet
// reports the target version and, when the nodes can be asked (Ask), it runs the operating system image of the
// release. The packaged components snapshot and availability check of the in place upgrade are not run for this
// strategy.
func (r *KubernetesReconciler) reconcileReplace(ctx context.Context, config *upgrade.Config) (*upgrade.PhaseStatus, error) {
	if err := deleteReleasePlans(ctx, r.Client, config.ReleaseNamespacedName.Name, plan.IsKubernetes); err != nil {
		return nil, fmt.Errorf("deleting Kubernetes upgrade plans: %w", err)
	}

	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes); err != nil {
		return nil, fmt.Errorf("listing cluster nodes: %w", err)
	}

	version, total := config.Kubernetes.Version, len(allNodes.Items)
	osImage := r.replaceTarget(config)

	if osImage == "" {
		replaced := len(ReplacedNodes(allNodes.Items, nil, version, ""))
		if total == 0 || replaced != total {
			return &upgrade.PhaseStatus{
				State:   lifecyclev1alpha1.UpgradeInProgress,
				Message: fmt.Sprintf("Upgrade strategy Replace: waiting for nodes to be replaced, %d of %d run %s", replaced, total, version),
			}, nil
		}
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeSucceeded,
			Message: fmt.Sprintf("All %d nodes run %s (replaced)", total, version),
		}, nil
	}

	// A machine that joins is asked as soon as it is there: the probe plan selects every node, also later ones.
	answers, missing, _, err := r.Ask(ctx, config.ReleaseNamespacedName, config.ReleaseVersion, allNodes.Items)
	if err != nil {
		return nil, fmt.Errorf("asking the nodes which operating system image they run: %w", err)
	}
	replaced := len(ReplacedNodes(allNodes.Items, answers, version, osImage))

	if total == 0 || replaced != total {
		message := fmt.Sprintf("Upgrade strategy Replace: waiting for nodes to be replaced, %d of %d are machines of release %s (Kubernetes %s, operating system image %s)",
			replaced, total, config.ReleaseVersion, version, osImage)
		if len(missing) > 0 {
			message += fmt.Sprintf("; %d have not said yet which image they run", len(missing))
		}
		return &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: message}, nil
	}

	// Every node has answered: the probe plan is not needed any more (as at the end of the operating system phase).
	probe := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: plan.NodeProbeName(config.ReleaseVersion)}}
	if err := r.Delete(ctx, probe); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("deleting plan %q: %w", probe.Name, err)
	}

	return &upgrade.PhaseStatus{
		State:   lifecyclev1alpha1.UpgradeSucceeded,
		Message: fmt.Sprintf("All %d nodes are machines of release %s: Kubernetes %s, operating system image %s (replaced)", total, config.ReleaseVersion, version, osImage),
	}, nil
}

// preparePlans determines which types of Kubernetes SUC Plans does the cluster need and returns a list of ordered SUC plans ready for reconciliation.
// Control plane plans are always ordered before worker plans, ensuring that all control-plane nodes are upgraded before any worker upgrade
// operation starts.
func (r *KubernetesReconciler) preparePlans(ctx context.Context, config *upgrade.Config) ([]*upgradecattlev1.Plan, error) {
	k8sConfig := config.Kubernetes
	cpPlan := plan.KubernetesControlPlane(config.ReleaseNamespacedName.Name, config.ReleaseVersion, k8sConfig.Version, k8sConfig.DrainOpts.ControlPlane)
	planList := []*upgradecattlev1.Plan{cpPlan}

	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes); err != nil {
		return nil, fmt.Errorf("listing cluster nodes: %w", err)
	}

	wkPlan := plan.KubernetesWorker(config.ReleaseNamespacedName.Name, config.ReleaseVersion, k8sConfig.Version, k8sConfig.DrainOpts.Worker, k8sConfig.WorkerConcurrency)
	rollout(config).Apply(cpPlan, true)
	rollout(config).Apply(wkPlan, false)

	// A worker plan that has been created stays part of the phase when the cluster
	// has no worker nodes at the moment, see the OS reconciler.
	include, err := workerPlanRequired(ctx, r.Client, wkPlan, allNodes.Items)
	if err != nil {
		return nil, err
	}

	if include {
		planList = append(planList, wkPlan)
	}

	if config.OnePass {
		// With one pass per node the Kubernetes plans are only needed for the nodes that their pass did not bring
		// to the version of the release. The others have been drained and restarted for it once and are left alone.
		for _, p := range planList {
			excludeNodesAtKubernetesVersion(p, allNodes.Items, k8sConfig.Version)
		}
	}

	return planList, nil
}

// excludeNodesAtKubernetesVersion narrows the node selector of the given Kubernetes plan, so that SUC does not cordon,
// drain and run a job on the nodes whose kubelet reports the target version already. The plan is not changed when no
// node of its kind reports that version.
//
// A SUC Plan is not changed once it exists, so this only has an effect when the plan is created: a node that joins
// the cluster later is not in the list and is upgraded by the plan like any other node.
func excludeNodesAtKubernetesVersion(p *upgradecattlev1.Plan, nodes []corev1.Node, targetVersion string) {
	if p.Spec.NodeSelector == nil {
		return
	}

	selector, err := metav1.LabelSelectorAsSelector(p.Spec.NodeSelector)
	if err != nil {
		return
	}

	var done []string
	for _, node := range nodes {
		hostname := node.Labels[corev1.LabelHostname]
		if hostname == "" || !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		if kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, targetVersion) {
			done = append(done, hostname)
		}
	}

	if len(done) == 0 {
		return
	}

	slices.Sort(done)
	p.Spec.NodeSelector.MatchExpressions = append(p.Spec.NodeSelector.MatchExpressions, metav1.LabelSelectorRequirement{
		Key:      corev1.LabelHostname,
		Operator: metav1.LabelSelectorOpNotIn,
		Values:   done,
	})
}

// nodesOfKind lists the control plane nodes, or the worker nodes, of the cluster.
func (r *KubernetesReconciler) nodesOfKind(ctx context.Context, controlPlane bool) ([]corev1.Node, error) {
	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes); err != nil {
		return nil, err
	}

	return slices.DeleteFunc(allNodes.Items, func(node corev1.Node) bool {
		_, isControlPlane := node.Labels[plan.ControlPlaneLabel]
		return isControlPlane != controlPlane
	}), nil
}

// plansRequired reports whether the given Kubernetes SUC Plans have to be reconciled,
// together with the nodes of the cluster that the decision is based on.
//
// SUC applies a Plan to every node matched by its selector and has no means of skipping the
// cordon and drain for a node on which the upgrade job would have nothing to do. Plans are therefore
// not created at all when the kubelet of every node already reports the target version.
//
// Plans that already exist are always reconciled, so that an upgrade which has been started
// is tracked until its Plans complete. The decision is made for the cluster as a whole, because the
// worker Plan waits for the control plane Plan to exist before it lets the workers proceed.
func (r *KubernetesReconciler) plansRequired(ctx context.Context, plans []*upgradecattlev1.Plan, targetVersion string) (bool, []corev1.Node, error) {
	for _, p := range plans {
		err := r.Get(ctx, client.ObjectKeyFromObject(p), &upgradecattlev1.Plan{})
		if err == nil {
			return true, nil, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, nil, fmt.Errorf("retrieving plan %q: %w", p.Name, err)
		}
	}

	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes); err != nil {
		return false, nil, fmt.Errorf("listing cluster nodes: %w", err)
	}

	if len(allNodes.Items) == 0 {
		return true, nil, nil
	}

	for _, node := range allNodes.Items {
		if !kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, targetVersion) {
			return true, nil, nil
		}
	}

	return false, allNodes.Items, nil
}

// allNodesAtKubernetesVersion returns true if all nodes have the target Kubernetes version.
// Returns false if no nodes are provided.
// A node is considered upgraded when:
// - It is in Ready condition
// - It is not marked as unschedulable
// - Its kubelet version matches the target version
func allNodesAtKubernetesVersion(nodes []corev1.Node, targetVersion string) bool {
	if len(nodes) == 0 {
		return false
	}

	for _, node := range nodes {
		if !isNodeReady(&node) {
			return false
		}

		if node.Spec.Unschedulable {
			return false
		}

		if !kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, targetVersion) {
			return false
		}
	}

	return true
}

// nodesNotUpgraded names the nodes that allNodesAtKubernetesVersion waits for, each with what it waits for,
// so that the phase message says which node keeps the phase from completing.
func nodesNotUpgraded(nodes []corev1.Node, targetVersion string) string {
	waiting := nodesWaitedFor(nodes, targetVersion)
	out := make([]string, 0, len(waiting))
	for _, w := range waiting {
		out = append(out, fmt.Sprintf("%s (%s)", w.Name, w.Why))
	}
	if len(out) == 0 {
		return "no nodes found"
	}
	return strings.Join(out, "; ")
}

// nodesWaitedFor returns the nodes that allNodesAtKubernetesVersion waits for, each with what it waits for.
func nodesWaitedFor(nodes []corev1.Node, targetVersion string) []waitingNode {
	var out []waitingNode
	for i := range nodes {
		node := &nodes[i]
		var why []string
		if !isNodeReady(node) {
			why = append(why, "not ready")
		}
		if node.Spec.Unschedulable {
			why = append(why, "cordoned")
		}
		if !kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, targetVersion) {
			why = append(why, "runs "+node.Status.NodeInfo.KubeletVersion)
		}
		if len(why) > 0 {
			out = append(out, waitingNode{Name: node.Name, Why: strings.Join(why, ", ")})
		}
	}
	return out
}

// isNodeReady returns true if the node has a Ready condition with status True.
func isNodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// KubeletVersionMatches reports whether a node that reports the given kubelet version runs the target Kubernetes version.
func KubeletVersionMatches(kubeletVersion, targetVersion string) bool {
	return kubeletVersionMatches(kubeletVersion, targetVersion)
}

// kubeletVersionMatches checks if the kubelet version matches the target version.
// Handles version format differences (e.g., "v1.30.0" vs "1.30.0").
func kubeletVersionMatches(kubeletVersion, targetVersion string) bool {
	// Normalize both versions by removing 'v' prefix if present
	kubelet := strings.TrimPrefix(kubeletVersion, "v")
	target := strings.TrimPrefix(targetVersion, "v")

	return kubelet == target
}
