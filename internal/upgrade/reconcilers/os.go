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
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
)

// OSReconciler ensures that the operating system of the cluster nodes reflects the desired release state.
type OSReconciler struct {
	client.Client
	sucReconciler PlanReconciler

	// PackagedComponents takes the snapshot of the packaged components of the Kubernetes distribution that
	// the Kubernetes phase compares against. It is only used when nodes are upgraded in one pass, because the
	// Kubernetes version then changes during this phase. Optional.
	PackagedComponents KubernetesPackagedComponentsHandler
}

func NewOSReconciler(c client.Client, sucReconciler PlanReconciler) *OSReconciler {
	return &OSReconciler{Client: c, sucReconciler: sucReconciler}
}

func (r *OSReconciler) Phase() upgrade.Phase {
	return upgrade.PhaseOS
}

func (r *OSReconciler) Reconcile(ctx context.Context, config *upgrade.Config) (*upgrade.PhaseStatus, error) {
	if config == nil || config.OS == nil {
		return r.Phase().SkippedStatus(), nil
	}

	logger := log.FromContext(ctx)
	osConfig := config.OS
	logger.Info("Reconciling OS upgrade",
		"image", osConfig.Image,
		"version", osConfig.Version,
		"release", config.ReleaseNamespacedName.Name)

	// prepare an ordered list of SUC Plans for the different node types of the cluster.
	plans, nodes, onePass, err := r.preparePlans(ctx, config)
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

	// reconcile each plan in the prepared list.
	for i, p := range plans {
		// One pass: a worker node takes the Kubernetes version of the release with its reboot, which it may only do
		// when the control plane is on that version and serves. A completed control plane plan says that the jobs
		// have ended, not that every control plane node is back, so the worker plan is not created before they are.
		if onePass && i > 0 {
			hold, err := r.holdWorkerPlan(ctx, p, nodes)
			if err != nil {
				return nil, err
			}
			if hold != nil {
				return hold, nil
			}
		}

		result, err := r.sucReconciler.Reconcile(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("reconciling OS upgrade plan %q: %w", p.Name, err)
		}

		// If the plan is not in a 'Complete' status, return its current status.
		// This ensures that we do not start any reconciliation of another plan before the
		// first plan in the list has completed.
		if result.Status.State != lifecyclev1alpha1.PlanComplete {
			return result.Status, nil
		}

		logger.Info("OS upgrade plan completed",
			"plan", p.Name,
			"namespace", p.Namespace,
			"applied_on", getNodeNamesFromList(result.Nodes),
		)
	}

	return &upgrade.PhaseStatus{
		State:   lifecyclev1alpha1.UpgradeSucceeded,
		Message: "All nodes upgraded successfully",
	}, nil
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

// preparePlans determines which types of SUC Plans does the cluster need and returns a list of ordered SUC plans ready for reconciliation,
// together with the nodes of the cluster.
// Control plane plans are always ordered before worker plans, ensuring that all control-plane nodes are upgraded before any worker upgrade
// operation starts.
//
// With the one pass option, and as long as a node does not run the Kubernetes version of the release, the plans also bring
// the nodes to that version and the returned flag is set: the worker plan is then only created when all control plane
// nodes are back.
func (r *OSReconciler) preparePlans(ctx context.Context, config *upgrade.Config) ([]*upgradecattlev1.Plan, []corev1.Node, bool, error) {
	osConfig := config.OS

	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes); err != nil {
		return nil, nil, false, fmt.Errorf("listing cluster nodes: %w", err)
	}

	releaseName := config.ReleaseNamespacedName.Name
	onePass := onePassRequired(config, allNodes.Items)

	var cpPlan *upgradecattlev1.Plan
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

	if !isControlPlaneOnlyCluster(allNodes.Items) {
		var wkPlan *upgradecattlev1.Plan
		if onePass {
			wkPlan, err = plan.OSWorkerOnePass(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, config.Kubernetes.Version, osConfig.DrainOpts.Worker)
		} else {
			wkPlan, err = plan.OSWorker(releaseName, osConfig.Image, osConfig.Version, config.ReleaseVersion, osConfig.DrainOpts.Worker)
		}
		if err != nil {
			return nil, nil, false, fmt.Errorf("generating OS worker plan: %w", err)
		}
		planList = append(planList, wkPlan)
	}

	return planList, allNodes.Items, onePass, nil
}

// onePassRequired reports whether the OS plans also have to bring the nodes to the Kubernetes version of the release.
//
// That is the case when the option is set and at least one node does not report that version. When all nodes report it,
// the release does not change the Kubernetes version, or the nodes have been upgraded already: the OS plans are then the
// same as without the option. A SUC Plan is not changed once it exists, so the decision only matters when a plan is created.
func onePassRequired(config *upgrade.Config, nodes []corev1.Node) bool {
	if !config.OnePass || config.Kubernetes == nil || config.Kubernetes.Version == "" {
		return false
	}

	for _, node := range nodes {
		if !kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, config.Kubernetes.Version) {
			return true
		}
	}

	return false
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
