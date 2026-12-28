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

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// KubernetesWaitAnnotation on a Node records since when the Kubernetes phase of a release waits for the node (JSON,
// see kubernetesWait), for the time limit of the phase (ReleaseSpec.KubernetesNodeTimeout). It is written only while
// a limit is set and the phase waits for the node, and removed once the phase no longer waits for it. The record is
// kept on the node, so that the time counts on when the Lifecycle Manager restarts or another replica takes over.
const KubernetesWaitAnnotation = "lifecycle.suse.com/kubernetes-waiting-since"

// waitingNode is a node that the Kubernetes phase waits for, with what it waits for.
type waitingNode struct {
	Name string
	Why  string
}

// kubernetesWait is the record of KubernetesWaitAnnotation.
type kubernetesWait struct {
	// Version is the release version whose Kubernetes phase waits.
	Version string `json:"version"`
	// Since is when the phase began to wait for the node, or when the last retry on request was seen.
	Since time.Time `json:"since"`
	// Request is the retry request of the Release (lifecyclev1alpha1.RetryRequestedAnnotation) when the time began.
	// Another value starts the time again.
	Request string `json:"request,omitempty"`
}

func (r *KubernetesReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// applyingNotReady returns the nodes that the plan is being applied on and that are not ready: their upgrade job
// waits for them. A node that is ready is the job's to bring through (drain timeout, retries of the job).
func (r *KubernetesReconciler) applyingNotReady(ctx context.Context, p *upgradecattlev1.Plan) ([]waitingNode, error) {
	plan := &upgradecattlev1.Plan{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(p), plan); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading plan %q: %w", p.Name, err)
	}
	if len(plan.Status.Applying) == 0 {
		return nil, nil
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("listing cluster nodes: %w", err)
	}

	var out []waitingNode
	for i := range nodes.Items {
		node := &nodes.Items[i]
		// SUC lists the nodes that a plan is applied on by their hostname.
		applying := slices.Contains(plan.Status.Applying, node.Name) ||
			(node.Labels[corev1.LabelHostname] != "" && slices.Contains(plan.Status.Applying, node.Labels[corev1.LabelHostname]))
		if applying && !isNodeReady(node) {
			out = append(out, waitingNode{Name: node.Name, Why: "not ready, its upgrade job of plan " + plan.Name + " waits for it"})
		}
	}
	return out, nil
}

// limitWaits applies the time limit of the phase (Config.KubernetesNodeTimeout) to the nodes that the phase waits
// for. While the phase is in progress it records, on each node it waits for, since when (KubernetesWaitAnnotation);
// once one node has kept it waiting for the limit, the phase is Failed with that node. Records of nodes that the
// phase does not wait for any more are removed, and so are all records when no limit is set or the phase is not in
// progress.
//
// A failure of this kind changes nothing on the cluster: the phase has done what it does while it waits (no further
// plan is reconciled and no later phase starts, so nothing else is cordoned, drained or upgraded), and the node is
// left as it is. Hence:
//   - a node that comes back by itself is no longer waited for, and the phase goes on at the next reconcile without a
//     request: the failure clears, because what it reported is no longer true;
//   - a retry on request (a new value of lifecyclev1alpha1.RetryRequestedAnnotation) gives every node the phase waits
//     for the full limit again, as the retry on request of a plan that was given up does.
func (r *KubernetesReconciler) limitWaits(ctx context.Context, config *upgrade.Config, status *upgrade.PhaseStatus, waiting []waitingNode) (*upgrade.PhaseStatus, error) {
	limit := config.KubernetesNodeTimeout
	if limit <= 0 || status == nil || status.State != lifecyclev1alpha1.UpgradeInProgress {
		waiting = nil
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("listing cluster nodes: %w", err)
	}

	logger := log.FromContext(ctx)
	now := r.now().UTC().Truncate(time.Second)
	var over []string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		record, recorded := readKubernetesWait(node)
		at := slices.IndexFunc(waiting, func(w waitingNode) bool { return w.Name == node.Name })
		if at < 0 {
			if _, annotated := node.Annotations[KubernetesWaitAnnotation]; annotated {
				if err := r.writeKubernetesWait(ctx, node, nil); err != nil {
					return nil, err
				}
			}
			continue
		}

		if !recorded || record.Version != config.ReleaseVersion || record.Request != config.RetryRequest {
			if recorded && record.Version == config.ReleaseVersion {
				logger.Info("A retry on request gives the node the time limit of the Kubernetes phase again",
					"node", node.Name, "request", config.RetryRequest, "limit", limit.String())
			}
			record = kubernetesWait{Version: config.ReleaseVersion, Since: now, Request: config.RetryRequest}
			if err := r.writeKubernetesWait(ctx, node, &record); err != nil {
				return nil, err
			}
		}

		if now.Sub(record.Since) >= limit {
			over = append(over, fmt.Sprintf("%s (%s; waited for since %s)", node.Name, waiting[at].Why, record.Since.UTC().Format(time.RFC3339)))
		}
	}

	if len(over) == 0 {
		return status, nil
	}

	logger.Info("The Kubernetes phase waited for nodes longer than its time limit", "nodes", over, "limit", limit.String())
	return &upgrade.PhaseStatus{
		State: lifecyclev1alpha1.UpgradeFailed,
		Message: fmt.Sprintf("The Kubernetes phase waited longer than its limit of %s (kubernetesNodeTimeout) for: %s. "+
			"Nothing else is upgraded while it has failed, and the node is left as it is. "+
			"What to do: repair the node (for example start the RKE2 service on it, rke2-server or rke2-agent) or remove it from the cluster; "+
			"the phase then goes on by itself. To wait another %s, request a retry (annotation %s of the Release, any new value)",
			limit, strings.Join(over, "; "), limit, lifecyclev1alpha1.RetryRequestedAnnotation),
	}, nil
}

// readKubernetesWait reads the record of KubernetesWaitAnnotation of a node. A record that cannot be read is none.
func readKubernetesWait(node *corev1.Node) (kubernetesWait, bool) {
	value := node.Annotations[KubernetesWaitAnnotation]
	if value == "" {
		return kubernetesWait{}, false
	}
	var record kubernetesWait
	if err := json.Unmarshal([]byte(value), &record); err != nil || record.Since.IsZero() {
		return kubernetesWait{}, false
	}
	return record, true
}

// writeKubernetesWait sets the record of KubernetesWaitAnnotation of a node, or removes it (nil).
func (r *KubernetesReconciler) writeKubernetesWait(ctx context.Context, node *corev1.Node, record *kubernetesWait) error {
	patch := client.MergeFrom(node.DeepCopy())
	if record == nil {
		delete(node.Annotations, KubernetesWaitAnnotation)
	} else {
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[KubernetesWaitAnnotation] = string(data)
	}
	if err := r.Patch(ctx, node, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("recording on node %q since when the Kubernetes phase waits for it: %w", node.Name, err)
	}
	return nil
}
