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

// Package preflight holds the checks that the controller runs before an upgrade changes anything on the cluster.
//
// The outcome is written to the status of the Release (status.preflight and the condition PreflightPassed), so
// that it can be read through the Kubernetes API by whoever asked for the upgrade. A failed check blocks the
// upgrade and names what is wrong; the checks are repeated and the upgrade starts once they pass.
package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgradepath"
)

const (
	// DefaultMinFreeDiskBytes is the free space that every node must have for an upgrade unless configured otherwise.
	// An upgrade unpacks the operating system image into a new snapshot and pulls the images of the release.
	DefaultMinFreeDiskBytes int64 = 5 << 30

	// DefaultTimeout bounds every single request that a check makes.
	DefaultTimeout = 20 * time.Second
)

// FilesystemStats is the free space of a node as its kubelet reports it.
type FilesystemStats struct {
	// NodeAvailableBytes and NodeCapacityBytes describe the filesystem that holds the kubelet's data.
	NodeAvailableBytes int64
	NodeCapacityBytes  int64
	// ImageAvailableBytes describes the filesystem that holds the container images. Nil when not reported.
	ImageAvailableBytes *int64
}

// Checker runs the checks.
type Checker struct {
	Client client.Client

	// ReadFacts reads what the target release says about itself from its manifest image.
	ReadFacts func(ctx context.Context, registry, version string) (*release.Facts, error)
	// ImageReachable reports whether the manifest of an image can be read from its registry.
	ImageReachable func(ctx context.Context, imageRef string) error
	// NodeFilesystem returns the free space of a node. Nil leaves the check to the disk pressure
	// condition of the nodes alone.
	NodeFilesystem func(ctx context.Context, nodeName string) (*FilesystemStats, error)

	// MinFreeDiskBytes is the free space that every node must have. Zero means DefaultMinFreeDiskBytes.
	MinFreeDiskBytes int64
	// Timeout bounds every single request. Zero means DefaultTimeout.
	Timeout time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// Run makes all checks for the upgrade that the given Release asks for and returns their outcome.
// It reads only: nothing on the cluster or in a registry is changed.
func (c *Checker) Run(ctx context.Context, rel *lifecyclev1alpha1.Release) *lifecyclev1alpha1.PreflightStatus {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}

	facts, factsErr := c.readFacts(ctx, rel)

	checks := []lifecyclev1alpha1.PreflightCheck{
		c.checkUpgradePath(ctx, rel, facts, factsErr),
		c.checkRegistry(ctx, rel, facts, factsErr),
		c.checkDiskSpace(ctx),
	}

	checkedAt := metav1.NewTime(now().UTC().Truncate(time.Second))
	return &lifecyclev1alpha1.PreflightStatus{
		Version: rel.Spec.Version,
		Passed: !slices.ContainsFunc(checks, func(check lifecyclev1alpha1.PreflightCheck) bool {
			return check.State == lifecyclev1alpha1.PreflightFailed
		}),
		CheckedAt: &checkedAt,
		Checks:    checks,
	}
}

// Summary returns the failed checks of the given outcome as one text, for a condition message.
func Summary(status *lifecyclev1alpha1.PreflightStatus) string {
	if status == nil {
		return ""
	}

	var failed, unknown []string
	for _, check := range status.Checks {
		switch check.State {
		case lifecyclev1alpha1.PreflightFailed:
			failed = append(failed, fmt.Sprintf("%s: %s", check.Name, check.Message))
		case lifecyclev1alpha1.PreflightUnknown:
			unknown = append(unknown, check.Name)
		}
	}

	switch {
	case len(failed) > 0:
		return "The upgrade does not start: " + strings.Join(failed, "; ")
	case len(unknown) > 0:
		return "No check failed. Could not be checked: " + strings.Join(unknown, ", ")
	}
	return "All checks passed"
}

func (c *Checker) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Checker) readFacts(ctx context.Context, rel *lifecyclev1alpha1.Release) (*release.Facts, error) {
	if c.ReadFacts == nil {
		return nil, fmt.Errorf("no reader for release manifests is configured")
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	return c.ReadFacts(ctx, rel.Spec.Registry, rel.Spec.Version)
}

func check(name string, state lifecyclev1alpha1.PreflightCheckState, format string, args ...any) lifecyclev1alpha1.PreflightCheck {
	return lifecyclev1alpha1.PreflightCheck{Name: name, State: state, Message: fmt.Sprintf(format, args...)}
}

// checkUpgradePath applies the rules of the upgradepath package, the same that the admission webhook applies.
func (c *Checker) checkUpgradePath(ctx context.Context, rel *lifecyclev1alpha1.Release, facts *release.Facts, factsErr error) lifecyclev1alpha1.PreflightCheck {
	const name = lifecyclev1alpha1.PreflightCheckUpgradePath

	if factsErr != nil {
		return check(name, lifecyclev1alpha1.PreflightUnknown,
			"The upgrade path to release %s could not be checked: its release manifest could not be read", rel.Spec.Version)
	}

	current, err := upgradepath.CurrentOf(ctx, c.Client, rel)
	if err != nil {
		return check(name, lifecyclev1alpha1.PreflightUnknown, "The upgrade path could not be checked: %v", err)
	}

	if refusals := upgradepath.Check(current, *facts); len(refusals) > 0 {
		return check(name, lifecyclev1alpha1.PreflightFailed, "Release %s is not a valid upgrade for this cluster: %s", rel.Spec.Version, refusals.Error())
	}

	from := "what the nodes run"
	if current.ReleaseVersion != "" {
		from = "release " + current.ReleaseVersion
	}
	return check(name, lifecyclev1alpha1.PreflightPassed,
		"Release %s (line %q, Kubernetes %s) is a valid upgrade from %s: not a downgrade, the same line, not withdrawn, no Kubernetes minor version skipped",
		rel.Spec.Version, facts.Lineage, facts.KubernetesVersion, from)
}

// checkRegistry checks that the release manifest can be read, which the upgrade can not do without, and that the
// operating system image that it names can be read.
//
// Both are read from the pod of the Lifecycle Manager, not from the nodes. A node pulls the operating system
// image through its container runtime, which may be configured with a registry mirror that the pod does not
// know. An operating system image that the pod can not read is therefore reported as unknown, not as failed.
func (c *Checker) checkRegistry(ctx context.Context, rel *lifecyclev1alpha1.Release, facts *release.Facts, factsErr error) lifecyclev1alpha1.PreflightCheck {
	const name = lifecyclev1alpha1.PreflightCheckRegistryReachable

	manifestRef := release.ImageRef(rel.Spec.Registry, rel.Spec.Version)
	if factsErr != nil {
		return check(name, lifecyclev1alpha1.PreflightFailed, "The release manifest %s can not be read: %v", manifestRef, factsErr)
	}

	if facts.OSImage == "" || c.ImageReachable == nil {
		return check(name, lifecyclev1alpha1.PreflightPassed, "The release manifest %s was read", manifestRef)
	}

	reachCtx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	if err := c.ImageReachable(reachCtx, facts.OSImage); err != nil {
		return check(name, lifecyclev1alpha1.PreflightUnknown,
			"The release manifest %s was read. The operating system image %s could not be read from the Lifecycle Manager (%v); "+
				"the nodes may still reach it through a registry mirror", manifestRef, facts.OSImage, err)
	}

	return check(name, lifecyclev1alpha1.PreflightPassed,
		"The release manifest %s and the operating system image %s were read from the Lifecycle Manager", manifestRef, facts.OSImage)
}

// checkDiskSpace fails when a node reports disk pressure, or has less free space than required on the filesystem
// of its kubelet or of its container images. A node whose free space can not be read is reported as unknown.
func (c *Checker) checkDiskSpace(ctx context.Context) lifecyclev1alpha1.PreflightCheck {
	const name = lifecyclev1alpha1.PreflightCheckNodeDiskSpace

	nodes := &corev1.NodeList{}
	if err := c.Client.List(ctx, nodes); err != nil {
		return check(name, lifecyclev1alpha1.PreflightUnknown, "The nodes could not be listed: %v", err)
	}
	if len(nodes.Items) == 0 {
		return check(name, lifecyclev1alpha1.PreflightUnknown, "The cluster reports no node")
	}

	required := c.MinFreeDiskBytes
	if required <= 0 {
		required = DefaultMinFreeDiskBytes
	}

	var failed, unknown []string
	lowest, lowestNode := int64(-1), ""

	for i := range nodes.Items {
		node := &nodes.Items[i]

		if hasDiskPressure(node) {
			failed = append(failed, fmt.Sprintf("node %s reports disk pressure", node.Name))
			continue
		}

		if c.NodeFilesystem == nil {
			continue
		}

		statsCtx, cancel := context.WithTimeout(ctx, c.timeout())
		stats, err := c.NodeFilesystem(statsCtx, node.Name)
		cancel()
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("node %s: %v", node.Name, err))
			continue
		}

		available := stats.NodeAvailableBytes
		what := "its filesystem"
		if stats.ImageAvailableBytes != nil && *stats.ImageAvailableBytes < available {
			available, what = *stats.ImageAvailableBytes, "the filesystem of its container images"
		}

		if lowest < 0 || available < lowest {
			lowest, lowestNode = available, node.Name
		}

		if available < required {
			failed = append(failed, fmt.Sprintf("node %s has %s free on %s, an upgrade needs %s",
				node.Name, gib(available), what, gib(required)))
		}
	}

	switch {
	case len(failed) > 0:
		return check(name, lifecyclev1alpha1.PreflightFailed, "%s", strings.Join(failed, "; "))
	case len(unknown) > 0:
		return check(name, lifecyclev1alpha1.PreflightUnknown,
			"No node reports disk pressure. The free space could not be read on: %s", strings.Join(unknown, "; "))
	case c.NodeFilesystem == nil:
		return check(name, lifecyclev1alpha1.PreflightPassed, "No node of %d reports disk pressure (the free space is not read)", len(nodes.Items))
	}

	return check(name, lifecyclev1alpha1.PreflightPassed,
		"No node of %d reports disk pressure and every node has at least %s free (lowest: %s on node %s)",
		len(nodes.Items), gib(required), gib(lowest), lowestNode)
}

func hasDiskPressure(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeDiskPressure && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func gib(bytes int64) string {
	return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(1<<30))
}

// kubeletSummary is the part of the kubelet's stats summary that the disk space check reads.
type kubeletSummary struct {
	Node struct {
		Fs *struct {
			AvailableBytes *int64 `json:"availableBytes"`
			CapacityBytes  *int64 `json:"capacityBytes"`
		} `json:"fs"`
		Runtime *struct {
			ImageFs *struct {
				AvailableBytes *int64 `json:"availableBytes"`
			} `json:"imageFs"`
		} `json:"runtime"`
	} `json:"node"`
}

// ParseKubeletSummary reads the free space of a node from the stats summary of its kubelet.
func ParseKubeletSummary(data []byte) (*FilesystemStats, error) {
	var summary kubeletSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return nil, fmt.Errorf("parsing kubelet stats summary: %w", err)
	}

	if summary.Node.Fs == nil || summary.Node.Fs.AvailableBytes == nil {
		return nil, fmt.Errorf("the kubelet reports no free space for the node filesystem")
	}

	stats := &FilesystemStats{NodeAvailableBytes: *summary.Node.Fs.AvailableBytes}
	if summary.Node.Fs.CapacityBytes != nil {
		stats.NodeCapacityBytes = *summary.Node.Fs.CapacityBytes
	}
	if summary.Node.Runtime != nil && summary.Node.Runtime.ImageFs != nil {
		stats.ImageAvailableBytes = summary.Node.Runtime.ImageFs.AvailableBytes
	}

	return stats, nil
}

// NewKubeletFilesystemReader returns a NodeFilesystem function that asks the kubelet of a node for its stats
// summary through the API server (GET /api/v1/nodes/<name>/proxy/stats/summary). It needs the permission to
// "get" the resource "nodes/proxy".
func NewKubeletFilesystemReader(config *rest.Config) (func(ctx context.Context, nodeName string) (*FilesystemStats, error), error) {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("creating Kubernetes client: %w", err)
	}

	return func(ctx context.Context, nodeName string) (*FilesystemStats, error) {
		data, err := clientset.CoreV1().RESTClient().Get().
			Resource("nodes").Name(nodeName).SubResource("proxy").Suffix("stats", "summary").
			DoRaw(ctx)
		if err != nil {
			return nil, fmt.Errorf("reading kubelet stats summary: %w", err)
		}

		return ParseKubeletSummary(data)
	}, nil
}
