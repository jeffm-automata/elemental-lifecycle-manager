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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
)

// NodeAsker asks the given nodes what they run (OSReconciler.AskNodes): every answer known so far, the nodes that
// have not answered, and whether the time given to them has passed.
type NodeAsker func(ctx context.Context, releaseNN types.NamespacedName, releaseVersion string, nodes []corev1.Node) (map[string]nodeprobe.Result, []string, bool, error)

// ReplacedNodes returns the sorted names of the nodes that count as replaced for the Replace strategy: the kubelet
// runs the target Kubernetes version AND the node said (node probe) that it runs the operating system image of the
// target release.
//
// The kubelet version alone does not tell an old machine from a new one when a release changes only the operating
// system image (a carried release on the same RKE2): every old node already runs the target Kubernetes version, so the
// phase was done before the first machine was replaced (L49: Applied 17 minutes before the last old machine was gone).
// The image a node runs is what the node probe reads on the node itself: the release marker of the node image it was
// created from (/etc/elemental/release.yaml, osImage), or the image it was deployed from after an upgrade in place
// (/etc/elemental/deployment.yaml). An old machine names the image of the release it was created from; a machine
// created from the node image of the target release names the target image.
//
// A node that has not answered does not count. Without an operating system image in the release (osImage empty) the
// kubelet version is all there is to compare.
func ReplacedNodes(nodes []corev1.Node, answers map[string]nodeprobe.Result, kubernetesVersion, osImage string) []string {
	var out []string
	for i := range nodes {
		node := &nodes[i]
		if !kubeletVersionMatches(node.Status.NodeInfo.KubeletVersion, kubernetesVersion) {
			continue
		}
		if osImage != "" {
			answer, ok := answers[node.Name]
			if !ok || answer.Error != "" || !answerIsFor(answer, node) || !nodeprobe.SameImage(answer.OSImage, osImage) {
				continue
			}
		}
		out = append(out, node.Name)
	}
	slices.Sort(out)
	return out
}

// answerIsFor reports whether an answer was given by this node object, and not by an earlier node of the same name
// (a machine that was replaced by one with the same host name). Answers without the node's UID are taken as they are.
func answerIsFor(answer nodeprobe.Result, node *corev1.Node) bool {
	return answer.NodeUID == "" || node.UID == "" || answer.NodeUID == string(node.UID)
}

// StoredProbeAnswers returns the answers of the nodes for a release version, as the node probe keeps them beside the
// cached manifests. None are kept: an empty map.
func StoredProbeAnswers(ctx context.Context, c client.Client, namespace, releaseVersion string) (map[string]nodeprobe.Result, error) {
	cache := &release.ManifestCache{Client: c}
	answers := map[string]nodeprobe.Result{}
	if stored, found, err := cache.GetValue(ctx, namespace, probeKey(releaseVersion)); err != nil {
		return nil, fmt.Errorf("reading the answers of the nodes: %w", err)
	} else if found {
		_ = json.Unmarshal([]byte(stored), &answers)
	}
	return answers, nil
}

// replaceTarget returns the operating system image that a replaced node must run, or "" when the nodes can not be
// asked (no NodeAsker) or the release names no image: then the kubelet version is all that is compared.
func (r *KubernetesReconciler) replaceTarget(config *upgrade.Config) string {
	if r.Ask == nil || config.OS == nil {
		return ""
	}
	return config.OS.Image
}
