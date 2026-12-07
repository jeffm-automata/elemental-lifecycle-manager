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

// Package upgradepath decides whether a cluster may be taken from what it runs to a target release.
//
// The same rules are applied twice: by the admission webhook, so that an invalid target is refused when it is
// asked for (also in a server-side dry run), and by the pre-flight of the controller, which runs before an upgrade
// changes anything and covers what the webhook could not check at admission time.
package upgradepath

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"

	"github.com/suse/elemental-lifecycle-manager/internal/release"
)

// Reason says which rule refused a target.
type Reason string

const (
	// ReasonDowngrade: the target is older than what the cluster runs.
	ReasonDowngrade Reason = "Downgrade"
	// ReasonOtherLine: the target belongs to another line of releases than the cluster.
	ReasonOtherLine Reason = "OtherLine"
	// ReasonWithdrawn: the publisher withdrew the target.
	ReasonWithdrawn Reason = "Withdrawn"
	// ReasonSkippedMinor: the target skips a Kubernetes minor version.
	ReasonSkippedMinor Reason = "SkippedMinor"
)

// Refusal is one reason why a target is not a valid upgrade.
type Refusal struct {
	Reason  Reason
	Message string
}

func (r Refusal) Error() string { return r.Message }

// Refusals is the list of all reasons why a target is refused.
type Refusals []Refusal

func (r Refusals) Error() string {
	messages := make([]string, 0, len(r))
	for _, refusal := range r {
		messages = append(messages, refusal.Message)
	}
	return strings.Join(messages, "; ")
}

// Has reports whether the target was refused for the given reason.
func (r Refusals) Has(reason Reason) bool {
	for _, refusal := range r {
		if refusal.Reason == reason {
			return true
		}
	}
	return false
}

// Node is what the checks need to know about a node of the cluster.
type Node struct {
	Name string
	// KubeletVersion as the node reports it, e.g. "v1.37.1+rke2r1".
	KubeletVersion string
}

// Current describes what the cluster runs.
type Current struct {
	// ReleaseVersion is the applied release (Release.status.version). Empty when no Release was ever applied
	// on the cluster: the first Release. What the cluster runs is then known from its nodes alone.
	ReleaseVersion string
	// Lineage is the name that the manifest of the applied release states. Empty when unknown.
	Lineage string
	// Registry is the repository that the applied release came from. Empty when unknown.
	// Used only when Lineage is unknown.
	Registry string
	// Nodes of the cluster.
	Nodes []Node
}

// Check applies the upgrade path rules and returns every reason for which the target is refused; nil when it
// is a valid upgrade.
//
//   - Withdrawn: the publisher withdrew the target.
//   - Downgrade: the target version is lower than the applied release, or the Kubernetes version of the target
//     is lower than the one a node runs. The second form is the only one that can be known for the first Release
//     of a cluster.
//   - OtherLine: the lineage of the target differs from that of the applied release. When the lineage of the
//     applied release is unknown, the last path element of the two repositories must be equal instead. For the
//     first Release of a cluster, the Kubernetes distribution of the target (RKE2, K3s) must be the one that
//     the nodes run.
//   - SkippedMinor: the Kubernetes minor version of the target is more than one above the lowest one that a
//     node runs. Kubernetes does not support skipping a minor version.
//
// A target of the same version as the applied release is not looked at here: it is no upgrade.
func Check(current Current, target release.Facts) Refusals {
	var refusals Refusals

	if target.Withdrawn {
		message := fmt.Sprintf("release %s is withdrawn by its publisher and can not be applied", target.Version)
		if target.WithdrawnReason != "" {
			message += ": " + target.WithdrawnReason
		}
		refusals = append(refusals, Refusal{Reason: ReasonWithdrawn, Message: message})
	}

	if r := checkDowngrade(current, target); r != nil {
		refusals = append(refusals, *r)
	}

	if r := checkLine(current, target); r != nil {
		refusals = append(refusals, *r)
	}

	if r := checkSkippedMinor(current, target); r != nil {
		refusals = append(refusals, *r)
	}

	return refusals
}

func checkDowngrade(current Current, target release.Facts) *Refusal {
	if current.ReleaseVersion != "" {
		targetVersion, err := version.Parse(target.Version)
		if err == nil {
			if cmp, err := targetVersion.Compare(current.ReleaseVersion); err == nil && cmp < 0 {
				return &Refusal{Reason: ReasonDowngrade, Message: fmt.Sprintf(
					"downgrade refused: release %s is lower than the applied release %s", target.Version, current.ReleaseVersion)}
			}
		}
	}

	targetK8s, err := version.ParseGeneric(target.KubernetesVersion)
	if err != nil {
		return nil
	}

	for _, node := range current.Nodes {
		nodeK8s, err := version.ParseGeneric(node.KubeletVersion)
		if err != nil {
			continue
		}

		if targetK8s.LessThan(nodeK8s) {
			return &Refusal{Reason: ReasonDowngrade, Message: fmt.Sprintf(
				"downgrade refused: release %s carries Kubernetes %s, node %s runs the newer %s",
				target.Version, target.KubernetesVersion, node.Name, node.KubeletVersion)}
		}
	}

	return nil
}

func checkLine(current Current, target release.Facts) *Refusal {
	if current.ReleaseVersion != "" {
		switch {
		case current.Lineage != "" && target.Lineage != "":
			if current.Lineage != target.Lineage {
				return &Refusal{Reason: ReasonOtherLine, Message: fmt.Sprintf(
					"release %s belongs to another line of releases (%s); the cluster runs %s of the line %s",
					target.Version, target.Lineage, current.ReleaseVersion, current.Lineage)}
			}
		case current.Registry != "" && target.Registry != "":
			if repositoryName(current.Registry) != repositoryName(target.Registry) {
				return &Refusal{Reason: ReasonOtherLine, Message: fmt.Sprintf(
					"release %s comes from another line of releases (repository %s); the cluster runs %s from %s",
					target.Version, repositoryName(target.Registry), current.ReleaseVersion, repositoryName(current.Registry))}
			}
		}
	}

	// What the nodes run says which Kubernetes distribution the cluster is built on, whatever is known
	// about its release. It is all that is known for the first Release of a cluster.
	targetDistribution := Distribution(target.KubernetesVersion)
	if targetDistribution == "" {
		return nil
	}

	for _, node := range current.Nodes {
		if nodeDistribution := Distribution(node.KubeletVersion); nodeDistribution != "" && nodeDistribution != targetDistribution {
			return &Refusal{Reason: ReasonOtherLine, Message: fmt.Sprintf(
				"release %s belongs to another line of releases: it carries the Kubernetes distribution %s (%s), node %s runs %s (%s)",
				target.Version, targetDistribution, target.KubernetesVersion, node.Name, nodeDistribution, node.KubeletVersion)}
		}
	}

	return nil
}

func checkSkippedMinor(current Current, target release.Facts) *Refusal {
	targetK8s, err := version.ParseGeneric(target.KubernetesVersion)
	if err != nil {
		return nil
	}

	var lowest *version.Version
	var lowestNode Node
	for _, node := range current.Nodes {
		nodeK8s, err := version.ParseGeneric(node.KubeletVersion)
		if err != nil {
			continue
		}

		if lowest == nil || nodeK8s.LessThan(lowest) {
			lowest, lowestNode = nodeK8s, node
		}
	}

	if lowest == nil || targetK8s.Major() != lowest.Major() || targetK8s.Minor() <= lowest.Minor()+1 {
		return nil
	}

	return &Refusal{Reason: ReasonSkippedMinor, Message: fmt.Sprintf(
		"release %s carries Kubernetes %s, node %s runs %s: an upgrade may not skip a Kubernetes minor version, "+
			"upgrade to a release with Kubernetes %d.%d first",
		target.Version, target.KubernetesVersion, lowestNode.Name, lowestNode.KubeletVersion, lowest.Major(), lowest.Minor()+1)}
}

var distributionRegex = regexp.MustCompile(`^[a-z0-9]*[a-z]`)

// Distribution returns the Kubernetes distribution that a version names in its build part:
// "rke2" for "v1.37.2+rke2r1", "k3s" for "v1.37.2+k3s1", "" when the version has none.
func Distribution(kubernetesVersion string) string {
	_, build, found := strings.Cut(kubernetesVersion, "+")
	if !found {
		return ""
	}

	// The build part is the distribution followed by its revision: "rke2r1", "k3s1".
	build = strings.ToLower(build)
	switch {
	case strings.HasPrefix(build, "rke2"):
		return "rke2"
	case strings.HasPrefix(build, "k3s"):
		return "k3s"
	}

	return distributionRegex.FindString(build)
}

// repositoryName returns the last path element of a release manifest repository.
func repositoryName(registry string) string {
	return path.Base(strings.TrimRight(strings.TrimPrefix(registry, "oci://"), "/"))
}
