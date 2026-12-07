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

package upgradepath

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
)

// CurrentOf collects what the cluster runs: the nodes, and what is known about the applied release.
//
// applied is the Release as it is stored, or nil when the cluster has none yet. Only its status and, when its
// spec names the applied version, its registry are used. The lineage of the applied release is read from the
// manifest that the controller cached when it applied it; it stays empty when there is none.
func CurrentOf(ctx context.Context, c client.Client, applied *lifecyclev1alpha1.Release) (Current, error) {
	current := Current{}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return current, fmt.Errorf("listing nodes: %w", err)
	}
	for i := range nodes.Items {
		current.Nodes = append(current.Nodes, Node{
			Name:           nodes.Items[i].Name,
			KubeletVersion: nodes.Items[i].Status.NodeInfo.KubeletVersion,
		})
	}

	if applied == nil || applied.Status.Version == "" {
		return current, nil
	}

	current.ReleaseVersion = applied.Status.Version
	if applied.Spec.Version == applied.Status.Version {
		current.Registry = applied.Spec.Registry
	}

	// A cache that can not be read leaves the lineage unknown, which the checks can live with.
	cache := &release.ManifestCache{Client: c}
	if manifest, err := cache.Get(ctx, applied.Namespace, applied.Status.Version); err == nil && manifest != nil {
		var solutionName, coreName string
		if manifest.SolutionExtension != nil && manifest.SolutionExtension.Metadata != nil {
			solutionName = manifest.SolutionExtension.Metadata.Name
		}
		if manifest.CorePlatform != nil && manifest.CorePlatform.Metadata != nil {
			coreName = manifest.CorePlatform.Metadata.Name
		}
		current.Lineage = release.LineageOf(solutionName, coreName)
	}

	return current, nil
}
