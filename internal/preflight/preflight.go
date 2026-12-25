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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgradepath"
)

const (
	// DefaultMinFreeDiskBytes is the free space that every node must have for an upgrade unless configured otherwise.
	// An upgrade unpacks the operating system image into a new snapshot and pulls the images of the release.
	//
	// What the number rests on (one lab run, 2026-12-07, 40 GiB disks, btrfs): two upgrades in a row, the first of
	// operating system, Kubernetes and charts and the second of the operating system alone, took the free space of
	// the fullest control plane node from 27.0 to 17.9 GiB, 9.1 GiB for both; the second ran on a worker that had
	// 7.5 GiB free. Nothing has been run with less. 5 GiB is therefore a floor below which an upgrade has never
	// been seen to work, not a measured need: set preflight.minFreeDiskGiB higher where the margin matters.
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
	// AskNodes asks the nodes what they run (the node probe that the operating system phase uses as well, see
	// reconcilers.OSReconciler.AskNodes): the answers so far, the nodes that have not answered, and whether their
	// time is up. Nil: the release that the nodes were installed from is not checked for the first Release.
	// It creates the probe plan when it does not exist; the plan neither cordons nor drains a node.
	AskNodes func(ctx context.Context, rel *lifecyclev1alpha1.Release, nodes []corev1.Node) (map[string]nodeprobe.Result, []string, bool, error)
	// NodeFilesystem returns the free space of a node. Nil leaves the check to the disk pressure
	// condition of the nodes alone.
	NodeFilesystem func(ctx context.Context, nodeName string) (*FilesystemStats, error)

	// MinFreeDiskBytes is the free space that every node must have. Zero means DefaultMinFreeDiskBytes.
	MinFreeDiskBytes int64
	// Timeout bounds every single request. Zero means DefaultTimeout.
	Timeout time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time

	// readings holds the last free space read on each node. See settle.
	readings sync.Map
}

const (
	// SettleAfter is the least time between two readings of the free space of a node that are compared.
	SettleAfter = 20 * time.Second
	// settleWithin is how old a reading may be to be compared with a new one.
	settleWithin = 5 * time.Minute
	// SettleTolerance is how far two readings may be apart and still agree.
	SettleTolerance int64 = 512 << 20
	// settleAttempts is the number of readings in a row that may disagree before the check fails for good.
	settleAttempts = 8
)

type diskReading struct {
	available int64
	at        time.Time
	// moving counts the readings in a row that did not agree with the one before.
	moving int
	// agreed says that this reading agreed with the one before it; judged is then the lower of the two.
	agreed bool
	judged int64
}

// settle compares the free space just read on a node with the reading before it.
//
// The number is not steady right after the disk changed: in the lab a btrfs filesystem showed 4.7 GB free right
// after a 14 GB file was written and gave about 10 GB back within two minutes, with the file still there. The
// kubelet's value and the node's own (df) agreed at every moment; it was the value that moved. A verdict on one
// reading taken in such a moment says nothing, so there is no verdict until two readings at least SettleAfter
// apart agree within SettleTolerance. The lower of the two is then what counts.
//
// It returns the free space to judge and true; or false, with the reading before (-1 when there is none) and
// the number of readings in a row that have disagreed.
func (c *Checker) settle(node string, available int64, now time.Time) (judged int64, settled bool, previous int64, moving int) {
	current := diskReading{available: available, at: now}

	stored, ok := c.readings.Load(node)
	if !ok {
		c.readings.Store(node, current)
		return 0, false, -1, 0
	}

	last := stored.(diskReading)
	age := now.Sub(last.at)
	switch {
	case age > settleWithin:
		// Too old to say anything about now.
		c.readings.Store(node, current)
		return 0, false, -1, 0
	case age < SettleAfter && last.agreed:
		// Too close to be a new pair, but the pair before agreed. That verdict holds for as long as the number
		// stays where it was: the checks run far more often than every SettleAfter (each run writes the status,
		// which starts the next), and without this a node was "agreed" in one run out of ten and no run ever
		// saw every node agreed (RUN-D, 3 + 2 nodes: Pending for 14 minutes, until stopped). A number that has
		// left the pair is a change: the verdict is gone and the comparing starts again from this reading.
		diff := available - last.available
		if diff < 0 {
			diff = -diff
		}
		if diff > SettleTolerance {
			current.moving = 1
			c.readings.Store(node, current)
			return 0, false, last.available, current.moving
		}
		return min(available, last.judged), true, last.available, 0
	case age < SettleAfter:
		// Too close to the reading before: keep that one and look again later.
		return 0, false, -1, last.moving
	}

	diff := available - last.available
	if diff < 0 {
		diff = -diff
	}
	if diff > SettleTolerance {
		current.moving = last.moving + 1
		c.readings.Store(node, current)
		return 0, false, last.available, current.moving
	}

	current.agreed, current.judged = true, min(available, last.available)
	c.readings.Store(node, current)
	return current.judged, true, last.available, 0
}

// Run makes all checks for the upgrade that the given Release asks for and returns their outcome.
// It changes nothing on the nodes, the charts or in a registry. The one object it may create is the node probe
// plan of the first Release of a cluster (checkInstalledRelease), which neither cordons nor drains a node.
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
	if installed, asked := c.checkInstalledRelease(ctx, rel, facts, factsErr); asked {
		checks = append(checks, installed)
	}

	has := func(state lifecyclev1alpha1.PreflightCheckState) bool {
		return slices.ContainsFunc(checks, func(check lifecyclev1alpha1.PreflightCheck) bool { return check.State == state })
	}

	checkedAt := metav1.NewTime(now().UTC().Truncate(time.Second))
	return &lifecyclev1alpha1.PreflightStatus{
		Version:   rel.Spec.Version,
		Passed:    !has(lifecyclev1alpha1.PreflightFailed) && !has(lifecyclev1alpha1.PreflightPending),
		Pending:   !has(lifecyclev1alpha1.PreflightFailed) && has(lifecyclev1alpha1.PreflightPending),
		CheckedAt: &checkedAt,
		Checks:    checks,
	}
}

// Summary returns the failed checks of the given outcome as one text, for a condition message.
func Summary(status *lifecyclev1alpha1.PreflightStatus) string {
	if status == nil {
		return ""
	}

	var failed, unknown, pending []string
	for _, check := range status.Checks {
		switch check.State {
		case lifecyclev1alpha1.PreflightFailed:
			failed = append(failed, fmt.Sprintf("%s: %s", check.Name, check.Message))
		case lifecyclev1alpha1.PreflightUnknown:
			unknown = append(unknown, check.Name)
		case lifecyclev1alpha1.PreflightPending:
			pending = append(pending, fmt.Sprintf("%s: %s", check.Name, check.Message))
		}
	}

	switch {
	case len(failed) > 0:
		return "The upgrade does not start: " + strings.Join(failed, "; ")
	case len(pending) > 0:
		return "The upgrade has not started yet, a check has no verdict: " + strings.Join(pending, "; ")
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

// checkInstalledRelease applies the upgrade path rules that need the release the cluster was installed from, for
// the first Release of a cluster. Such a Release has no applied release to compare with, and what the nodes report
// to the API (their Kubernetes version) does not tell a release of the same Kubernetes version that is older, or
// one of another line. The nodes still run their installation, whose release marker names the release manifest
// the node image was built from; the node probe reads it.
//
// Refused: a target of another line (the last path element of the manifest repository differs, as in the rule of
// the webhook when the lineage is unknown; or the line that the installed release's manifest states, read from its
// registry, differs from the target's) and a target older than the release a node was installed from. A node
// that does not answer in time, or whose answer does not tell, is not judged; when no node tells, the check is
// Unknown and does not block. It reports false when the check does not apply: a Release that has been applied
// before, or no probe.
func (c *Checker) checkInstalledRelease(ctx context.Context, rel *lifecyclev1alpha1.Release, facts *release.Facts, factsErr error) (lifecyclev1alpha1.PreflightCheck, bool) {
	const name = lifecyclev1alpha1.PreflightCheckInstalledRelease

	if c.AskNodes == nil || rel.Status.Version != "" {
		return lifecyclev1alpha1.PreflightCheck{}, false
	}

	nodes := &corev1.NodeList{}
	if err := c.Client.List(ctx, nodes); err != nil {
		return check(name, lifecyclev1alpha1.PreflightUnknown, "The nodes could not be listed: %v", err), true
	}
	if len(nodes.Items) == 0 {
		return check(name, lifecyclev1alpha1.PreflightUnknown, "The cluster reports no node"), true
	}

	answers, missing, timedOut, err := c.AskNodes(ctx, rel, nodes.Items)
	if err != nil {
		return check(name, lifecyclev1alpha1.PreflightUnknown, "The nodes could not be asked which release they were installed from: %v", err), true
	}
	if len(missing) > 0 && !timedOut {
		return check(name, lifecyclev1alpha1.PreflightPending, "Asking the nodes which release they were installed from: %d of %d have answered",
			len(nodes.Items)-len(missing), len(nodes.Items)), true
	}

	targetRepository := repositoryName(rel.Spec.Registry)
	if facts != nil && factsErr == nil && facts.Registry != "" {
		targetRepository = repositoryName(facts.Registry)
	}
	targetVersion, versionErr := version.Parse(rel.Spec.Version)

	var refusals, told []string
	silent := append([]string{}, missing...)
	lineages := map[string]string{}
	for i := range nodes.Items {
		node := nodes.Items[i].Name
		answer, ok := answers[node]
		if !ok {
			continue
		}
		repository, installed, tells := answer.InstalledFrom()
		if !tells {
			silent = append(silent, node)
			continue
		}
		told = append(told, fmt.Sprintf("%s: %s", node, installed))

		if repositoryName(repository) != targetRepository {
			refusals = append(refusals, fmt.Sprintf(
				"release %s comes from another line of releases (repository %s): node %s was installed from release %s of the repository %s",
				rel.Spec.Version, targetRepository, node, installed, repositoryName(repository)))
			continue
		}
		if line := c.installedLineage(ctx, lineages, repository, installed); line != "" && facts != nil && factsErr == nil &&
			facts.Lineage != "" && line != facts.Lineage {
			refusals = append(refusals, fmt.Sprintf(
				"release %s belongs to another line of releases (%s): node %s was installed from release %s of the line %s",
				rel.Spec.Version, facts.Lineage, node, installed, line))
			continue
		}
		if versionErr != nil {
			continue
		}
		if cmp, err := targetVersion.Compare(installed); err == nil && cmp < 0 {
			refusals = append(refusals, fmt.Sprintf(
				"downgrade refused: release %s is older than release %s, which node %s was installed from", rel.Spec.Version, installed, node))
		}
	}
	slices.Sort(silent)
	silent = slices.Compact(silent)

	switch {
	case len(refusals) > 0:
		return check(name, lifecyclev1alpha1.PreflightFailed, "Release %s is not a valid first release for this cluster: %s. "+
			"Set a release of the same line that is not older, or delete this Release to give the upgrade up (nothing has been changed)",
			rel.Spec.Version, strings.Join(refusals, "; ")), true
	case len(told) == 0:
		return check(name, lifecyclev1alpha1.PreflightUnknown,
			"No node said which release it was installed from (nodes that were upgraded before, or that have no release marker): %s",
			strings.Join(silent, ", ")), true
	}

	message := fmt.Sprintf("Release %s is not older than, and of the same line as, the release the nodes were installed from (%s)",
		rel.Spec.Version, strings.Join(told, ", "))
	if len(silent) > 0 {
		message += "; not told by: " + strings.Join(silent, ", ")
	}
	return check(name, lifecyclev1alpha1.PreflightPassed, "%s", message), true
}

// installedLineage returns the line of releases (the name its manifest states) of the release a node was installed
// from, read once per release from its registry; "" when it can not be read, which leaves the line unjudged.
func (c *Checker) installedLineage(ctx context.Context, seen map[string]string, repository, installed string) string {
	key := repository + ":" + installed
	if line, ok := seen[key]; ok {
		return line
	}
	seen[key] = ""
	if c.ReadFacts == nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	if facts, err := c.ReadFacts(ctx, repository, installed); err == nil && facts != nil {
		seen[key] = facts.Lineage
	}
	return seen[key]
}

// repositoryName returns the last path element of a release manifest repository, without a scheme or a tag.
func repositoryName(registry string) string {
	registry = strings.TrimRight(strings.TrimPrefix(strings.TrimSpace(registry), "oci://"), "/")
	if slash := strings.LastIndex(registry, "/"); slash >= 0 {
		registry = registry[slash+1:]
	}
	if colon := strings.Index(registry, ":"); colon >= 0 {
		registry = registry[:colon]
	}
	return registry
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

	var failed, unknown, pending []string
	lowest, lowestNode := int64(-1), ""
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}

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

		judged, settled, previous, moving := c.settle(node.Name, available, now())
		switch {
		case settled:
			available = judged
		case moving >= settleAttempts:
			failed = append(failed, fmt.Sprintf("the free space of node %s does not settle: %s, then %s, after %d readings; an upgrade needs %s that stay free",
				node.Name, gib(previous), gib(available), moving+1, gib(required)))
			continue
		case previous >= 0:
			pending = append(pending, fmt.Sprintf("the free space of node %s is changing (%s, then %s on %s): it is read again until two readings agree",
				node.Name, gib(previous), gib(available), what))
			continue
		default:
			pending = append(pending, fmt.Sprintf("node %s has %s free on %s: a second reading at least %s later has to agree",
				node.Name, gib(available), what, SettleAfter))
			continue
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
	case len(pending) > 0:
		return check(name, lifecyclev1alpha1.PreflightPending, "%s", strings.Join(pending, "; "))
	case len(unknown) > 0:
		return check(name, lifecyclev1alpha1.PreflightUnknown,
			"No node reports disk pressure. The free space could not be read on: %s", strings.Join(unknown, "; "))
	case c.NodeFilesystem == nil:
		return check(name, lifecyclev1alpha1.PreflightPassed, "No node of %d reports disk pressure (the free space is not read)", len(nodes.Items))
	}

	return check(name, lifecyclev1alpha1.PreflightPassed,
		"No node of %d reports disk pressure and every node has at least %s free in two readings that agree (lowest: %s on node %s)",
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
