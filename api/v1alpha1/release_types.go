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

package v1alpha1

import (
	"regexp"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Label identification for a Release resource.
const (
	ReleaseNameLabel    = "lifecycle.suse.com/release"
	ReleaseVersionLabel = "lifecycle.suse.com/version"
)

// Condition types for Release status.
const (
	// ConditionApplied indicates whether the release has been applied successfully.
	// True when all upgrade phase conditions (OS, Kubernetes, HelmCharts) are True.
	ConditionApplied = "Applied"
	// ConditionManifestResolved indicates whether the release manifest was successfully retrieved.
	ConditionManifestResolved = "ManifestResolved"
	// ConditionLCMUpgraded indicates the states of LCM upgrade.
	// Pending -> InProgress -> Succeeded/Failed
	ConditionLCMUpgraded = "LCMUpgraded"
	// ConditionOSUpgraded indicates the status of the OS upgrade.
	// Pending -> InProgress -> Succeeded/Failed
	ConditionOSUpgraded = "OSUpgraded"
	// ConditionKubernetesUpgraded indicates the status of the Kubernetes upgrade.
	// Pending -> InProgress -> Succeeded/Failed
	ConditionKubernetesUpgraded = "KubernetesUpgraded"
	// ConditionPriorityHelmChartsUpgraded indicates the status of a priority Helm chart upgrade that runs
	// before the standard upgrade workflow.
	// Pending -> InProgress -> Succeeded/Failed
	ConditionPriorityHelmChartsUpgraded = "PriorityHelmChartsUpgraded"
	// ConditionHelmChartsUpgraded indicates the status of Helm chart upgrade.
	// Pending -> InProgress -> Succeeded/Failed
	ConditionHelmChartsUpgraded = "HelmChartsUpgraded"
	// ConditionPreflightPassed indicates the outcome of the checks that run before an upgrade changes anything.
	// True when no check failed. False with reason Failed while a check fails: the upgrade does not start,
	// the checks are repeated, and the upgrade starts by itself once they pass. The details are in status.preflight.
	ConditionPreflightPassed = "PreflightPassed"
)

// RetryRequestedAnnotation on a Release asks for the upgrade of nodes to be tried again after it was given up:
// a plan whose job failed is retried MaxPlanRetries times and then left alone, because a job that keeps failing
// needs a person. When the person has looked, any new value of this annotation (the time, for instance) starts
// the retries again. It also tries the upgrade of a node that fell back from its trial boot once more (C59). The
// annotation is not part of the spec: it starts no new upgrade and changes no version.
const RetryRequestedAnnotation = "lifecycle.suse.com/retry-requested"

// Limits of ReleaseSpec.DrainTimeout.
const (
	MinDrainTimeout = time.Minute
	MaxDrainTimeout = 6 * time.Hour
)

// Limits of ReleaseSpec.KubernetesNodeTimeout when it is set to more than zero.
const (
	MinKubernetesNodeTimeout = time.Minute
	MaxKubernetesNodeTimeout = 24 * time.Hour
)

// WithdrawnAnnotation marks a release as withdrawn by whoever publishes it: an annotation of the OCI manifest
// (or index) of the release manifest image. The value is the reason. A withdrawn release stays in its registry,
// so that clusters which run it keep working, and is refused as an upgrade target.
// The release catalog uses the same key on its AvailableRelease resources.
const WithdrawnAnnotation = "lifecycle.suse.com/withdrawn"

// Names of the checks that run before an upgrade.
const (
	// PreflightCheckUpgradePath: the target is not a downgrade, not a release of another line, not withdrawn
	// and does not skip a Kubernetes minor version.
	PreflightCheckUpgradePath = "UpgradePath"
	// PreflightCheckRegistryReachable: the release manifest and the images the nodes pull for the upgrade can be read.
	PreflightCheckRegistryReachable = "RegistryReachable"
	// PreflightCheckNodeDiskSpace: no node reports disk pressure, and every node has the required free space.
	PreflightCheckNodeDiskSpace = "NodeDiskSpace"
	// PreflightCheckInstalledRelease: only for the first Release of a cluster, which has no applied release to
	// compare with. The target is not older than, and of the same line as, the release that the nodes were
	// installed from (their release marker, read by the node probe).
	PreflightCheckInstalledRelease = "InstalledRelease"
)

// PreflightCheckState is the outcome of one check.
// +kubebuilder:validation:Enum=Passed;Failed;Unknown;Pending
type PreflightCheckState string

const (
	// PreflightPassed: the check was made and found nothing.
	PreflightPassed PreflightCheckState = "Passed"
	// PreflightFailed: the check was made and blocks the upgrade.
	PreflightFailed PreflightCheckState = "Failed"
	// PreflightUnknown: the check could not be made. It does not block the upgrade.
	PreflightUnknown PreflightCheckState = "Unknown"
	// PreflightPending: the check has not come to a verdict yet, e.g. it waits for a second reading that agrees
	// with the first. The upgrade does not start; the check is made again shortly.
	PreflightPending PreflightCheckState = "Pending"
)

// Condition reasons for Release status.
const (
	// UpgradePending indicates that the upgrade process has not begun.
	UpgradePending = "Pending"

	// UpgradeInProgress indicates that the upgrade process has started.
	UpgradeInProgress = "InProgress"

	// UpgradeSkipped indicates that the upgrade has been skipped.
	UpgradeSkipped = "Skipped"

	// VersionApplied indicates that a phase has nothing to do because the version of the Release is the one
	// that is applied already: only the configuration of the release components was changed.
	VersionApplied = "VersionApplied"

	// UpgradeSucceeded indicates that the upgrade process has been successful.
	UpgradeSucceeded = "Succeeded"

	// UpgradeFailed indicates that the upgrade process has failed.
	UpgradeFailed = "Failed"

	// PlanComplete indicates that a SUC Plan related to the upgrade process has completed.
	PlanComplete = "PlanComplete"

	// K8sPackagedComponentsAvailable indicates that all packaged components related to a
	// Kubernetes distribution are available.
	K8sPackagedComponentsAvailable = "PackagedComponentsAvailable"
)

var namingRegex = regexp.MustCompile(`[^a-z0-9-]+`)

// SanitizeVersion converts a version string to a valid Kubernetes name suffix.
func SanitizeVersion(version string) string {
	norm := namingRegex.ReplaceAllString(strings.ToLower(version), "-")
	return strings.Trim(norm, "-")
}

// UpgradeStrategy specifies how the nodes of a cluster are brought to a release.
type UpgradeStrategy string

const (
	// UpgradeStrategyInPlace upgrades the operating system and Kubernetes of every node in place.
	UpgradeStrategyInPlace UpgradeStrategy = "InPlace"
	// UpgradeStrategyReplace leaves the nodes to an external actor that replaces them with
	// nodes that already run the target release.
	UpgradeStrategyReplace UpgradeStrategy = "Replace"
)

// ReleaseSpec defines the desired state of Release
// +kubebuilder:pruning:PreserveUnknownFields
type ReleaseSpec struct {
	// Version specifies the target version of the target release.
	Version string `json:"version"`
	// Registry specifies an OCI registry to fetch release metadata from.
	Registry string `json:"registry"`
	// DisableDrain specifies whether nodes drain should be disabled.
	// +optional
	DisableDrain bool `json:"disableDrain"`
	// DrainEveryNode drains also the node of a role that has only one node: the only control plane node of a
	// cluster, or its only worker node. Without it such a node is cordoned and not drained, because its
	// workloads may have nowhere else to run; its pods are then stopped by the reboot. With it every pod that
	// a drain moves is evicted before its node is rebooted, and the other nodes must have room for them.
	// It can not be combined with disableDrain.
	// +optional
	DrainEveryNode bool `json:"drainEveryNode,omitempty"`
	// WorkerConcurrency specifies the maximum number of worker nodes that are
	// upgraded at the same time during the operating system and Kubernetes upgrade phases.
	// Control plane nodes are always upgraded one at a time.
	// Defaults to 1.
	// +optional
	// +kubebuilder:validation:Minimum=1
	WorkerConcurrency *int32 `json:"workerConcurrency,omitempty"`
	// ControlPlaneConcurrency specifies the maximum number of control plane nodes that are upgraded at the
	// same time. Defaults to 1. A value that would take etcd below its quorum is refused when the Release is
	// written: with three control plane nodes only one can be away, with five two.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ControlPlaneConcurrency *int32 `json:"controlPlaneConcurrency,omitempty"`
	// DrainTimeout specifies how long a node is given to evict its workloads before its upgrade job is failed,
	// e.g. "10m". Defaults to 15 minutes. It has no effect on nodes that are not drained.
	// +optional
	DrainTimeout *metav1.Duration `json:"drainTimeout,omitempty"`
	// KubernetesNodeTimeout limits how long the Kubernetes phase waits for one node, e.g. "20m": a node that is not
	// ready, is cordoned or does not run the Kubernetes version of the release once its upgrade is done, or whose
	// upgrade job waits on it while it is not ready. When one node has kept the phase waiting for longer, the phase
	// fails with the node, and nothing else is upgraded until the node is repaired (the phase then goes on by
	// itself) or a retry is requested (lifecycle.suse.com/retry-requested), which gives every node the time again.
	// Unset or "0s": no limit, the phase waits for as long as it takes. Otherwise between one minute and 24 hours.
	// +optional
	KubernetesNodeTimeout *metav1.Duration `json:"kubernetesNodeTimeout,omitempty"`
	// UpgradeStrategy specifies how the nodes of the cluster reach the operating system and
	// Kubernetes versions of the target release.
	// InPlace, the default when empty, upgrades every node in place.
	// Replace means that the nodes are replaced by an external actor (e.g. a Cluster API rollout
	// to a node image of the target release). No node is upgraded in place, and the release is
	// applied once all nodes run the target Kubernetes version.
	// +optional
	// +kubebuilder:validation:Enum=InPlace;Replace
	UpgradeStrategy UpgradeStrategy `json:"upgradeStrategy,omitempty"`
	// ComponentConfig allows for additional configuration for components
	// defined in the target release.
	// +optional
	ComponentConfig *ComponentConfig `json:"componentConfiguration"`
}

// +kubebuilder:pruning:PreserveUnknownFields
type ComponentConfig struct {
	// Helm specifies configurations related to the helm release component.
	Helm []ChartConfig `json:"helm"`
}

// +kubebuilder:pruning:PreserveUnknownFields
type ChartConfig struct {
	// Chart refers to the chart as seen in the target release manifest.
	Chart string `json:"chart"`
	// PriorityUpgrade overrides the upgrade priority of the specified chart.
	// +optional
	PriorityUpgrade *bool `json:"priorityUpgrade,omitempty"`
	// Values allows for inline custom chart values specification.
	// +optional
	Values *apiextensionsv1.JSON `json:"values"`
	// ValuesFrom allows for custom chart values specification coming from a specific source.
	// +optional
	ValuesFrom ChartValuesFrom `json:"valuesFrom"`
}

// +kubebuilder:pruning:PreserveUnknownFields
type ChartValuesFrom struct {
	// SecretRef allows for custom chart values specification coming from a Kubernetes Secret
	// located under the "kube-system" namespace.
	SecretRef *SecretValueSource `json:"secretRef"`
}

// +kubebuilder:pruning:PreserveUnknownFields
type SecretValueSource struct {
	// Name is the Secret name as seen in the "kube-system" namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Keys specify the data entries containing the desired values as seen in the Secret.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	Keys []string `json:"keys"`
}

// PreflightCheck is the outcome of one check that ran before an upgrade.
type PreflightCheck struct {
	// Name of the check: UpgradePath, RegistryReachable or NodeDiskSpace.
	Name string `json:"name"`
	// State is Passed, Failed (blocks the upgrade), Unknown (the check could not be made; does not block) or
	// Pending (no verdict yet; the upgrade waits and the check is made again shortly).
	State PreflightCheckState `json:"state"`
	// Message says what was checked and, for a failed check, what is wrong, in one or more sentences.
	// +optional
	Message string `json:"message,omitempty"`
}

// PreflightStatus is the outcome of the checks that ran before the upgrade to a version.
type PreflightStatus struct {
	// Version is the release version that the checks were made for.
	Version string `json:"version"`
	// Passed is false when at least one check failed or is pending. The upgrade does not start while it is false.
	Passed bool `json:"passed"`
	// Pending is true when no check failed and at least one has no verdict yet.
	// +optional
	Pending bool `json:"pending,omitempty"`
	// CheckedAt is the time of the last run of the checks.
	// +optional
	CheckedAt *metav1.Time `json:"checkedAt,omitempty"`
	// Checks holds the outcome of every check.
	// +optional
	Checks []PreflightCheck `json:"checks,omitempty"`
}

// MaxFailedAttempts is the number of failed attempts that the status of a Release keeps.
const MaxFailedAttempts = 20

// FailedAttempt is one attempt of an upgrade job on a node that ended without success.
type FailedAttempt struct {
	// Node is the node that the attempt ran on.
	Node string `json:"node"`
	// Plan is the plan of the system upgrade controller that the job belongs to; it names the phase and the role.
	Plan string `json:"plan"`
	// Pod is the pod of the attempt.
	Pod string `json:"pod"`
	// Container is the container that ended without success ("drain", "cordon", "prepare", "upgrade"). Empty
	// when the pod failed as a whole, e.g. because its node went away.
	// +optional
	Container string `json:"container,omitempty"`
	// ExitCode is the exit code of the container.
	// +optional
	ExitCode *int32 `json:"exitCode,omitempty"`
	// Reason is the reason that the kubelet gives ("Error", "OOMKilled", "ContainerStatusUnknown", "NodeLost").
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is the termination message of the container or the message of the pod, shortened.
	// +optional
	Message string `json:"message,omitempty"`
	// At is the time at which the container ended, when the kubelet reports it; otherwise when it was seen.
	// +optional
	At *metav1.Time `json:"at,omitempty"`
}

// TrialFallback is a node whose new operating system snapshot was booted on trial and did not prove healthy: the boot
// assessment of the tool rebooted it into the snapshot it ran before, without help. The upgrade stops there; the node
// keeps running its previous operating system and the nodes that were not upgraded yet are left as they are.
type TrialFallback struct {
	// Node is the node that fell back.
	Node string `json:"node"`
	// Phase is the upgrade phase in which the node fell back ("OS").
	Phase string `json:"phase"`
	// Plan is the plan of the system upgrade controller whose job upgraded the node.
	Plan string `json:"plan"`
	// Message is what the node reported: the OS image that was tried, the snapshot it is back on and why the boot
	// assessment gave the trial up, shortened.
	// +optional
	Message string `json:"message,omitempty"`
	// At is when the fallback was reported.
	// +optional
	At *metav1.Time `json:"at,omitempty"`
}

// ReleaseProgress says how far the upgrade to spec.version has come.
//
// Percent is computed in one way: every node counts two steps (its operating system and its Kubernetes
// distribution are on the target), and the Lifecycle Manager upgrade, the priority charts and the remaining
// charts count one step each. Percent is the share of finished steps, rounded down; it is 100 only when the
// release is applied. While the configuration of the components alone is reconciled, the nodes count no step.
// Within one generation of the Release, Percent and NodesUpgraded do not go back.
//
// Once the release is applied, Percent stays 100 and NodesTotal and NodesUpgraded follow the nodes that the cluster
// has: a machine that joins later and is being brought to the release (status.catchUp) counts as not upgraded until
// it is, and a machine that leaves is no longer counted.
type ReleaseProgress struct {
	// Percent of the upgrade that is done, 0 to 100.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Percent int32 `json:"percent"`
	// NodesUpgraded is the number of nodes that run both the operating system and the Kubernetes version of the release.
	NodesUpgraded int32 `json:"nodesUpgraded"`
	// NodesTotal is the number of nodes of the cluster.
	NodesTotal int32 `json:"nodesTotal"`
	// Phase is the step the upgrade is at: Preflight, LCM, ManifestResolved, PriorityHelmCharts, OS, Kubernetes,
	// HelmCharts, or Done.
	// +optional
	Phase string `json:"phase,omitempty"`
	// CurrentNodes names the nodes that an upgrade job is running on right now.
	// +optional
	CurrentNodes []string `json:"currentNodes,omitempty"`
	// FailedNodes names the nodes on which an upgrade job has failed and has not succeeded since. The phase that
	// failed is the one whose condition has the reason Failed; its message holds the reason of the failure.
	// +optional
	FailedNodes []string `json:"failedNodes,omitempty"`
	// Summary is the same as one sentence, e.g. "2 of 5 nodes upgraded (46%), phase OS".
	// +optional
	Summary string `json:"summary,omitempty"`
}

// CatchUpStatus describes nodes that are being brought to a release that is applied already: a machine that
// joined the cluster after the upgrade, from a node image of an older release. It is the state of those nodes,
// not of the upgrade: the Applied condition stays True and the progress stays at 100.
type CatchUpStatus struct {
	// Nodes names the nodes that do not run the release yet, or that have not said what they run.
	// +optional
	Nodes []string `json:"nodes,omitempty"`
	// Message says what is being done about them, in the words of the phase that does it.
	// +optional
	Message string `json:"message,omitempty"`
	// Failed is set when a node could not be brought to the release.
	// +optional
	Failed bool `json:"failed,omitempty"`
	// Since is the time at which the first of these nodes was noticed.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
}

// ReleaseStatus defines the observed state of Release
type ReleaseStatus struct {
	// Version is the release version that is currently applied on the environment.
	Version string `json:"version"`
	// Conditions represent the current state of the release upgrade.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Preflight is the outcome of the checks that run before an upgrade changes anything.
	// +optional
	Preflight *PreflightStatus `json:"preflight,omitempty"`
	// Progress says how far the upgrade to spec.version has come.
	// +optional
	Progress *ReleaseProgress `json:"progress,omitempty"`
	// CatchUp is set while nodes that joined after the release was applied are brought to it. Empty otherwise.
	// +optional
	CatchUp *CatchUpStatus `json:"catchUp,omitempty"`
	// FailedAttempts holds the attempts of upgrade jobs on nodes that ended without success, the newest last, at
	// most MaxFailedAttempts of them. An attempt that failed is not a failed upgrade: the job tries again by itself
	// (a node that lost power during its upgrade boots the system it ran before, and the next attempt starts
	// over). The plans, their jobs and the pods with their logs are removed when a phase has succeeded; what an
	// attempt failed on is kept here. The list belongs to the generation of the Release.
	// +optional
	FailedAttempts []FailedAttempt `json:"failedAttempts,omitempty"`
	// TrialFallbacks names the nodes that fell back from the trial boot of their new operating system to the snapshot
	// they ran before, with the phase. Such a node stops the upgrade (the phase is Failed). The list belongs to the
	// generation of the Release.
	// +optional
	TrialFallbacks []TrialFallback `json:"trialFallbacks,omitempty"`
	// ObservedGeneration is the latest generation observed by the controller. Meant for internal use only.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// Release is the Schema for the releases API
type Release struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Release
	// +required
	Spec ReleaseSpec `json:"spec"`

	// status defines the observed state of Release
	// +optional
	Status ReleaseStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ReleaseList contains a list of Release
type ReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Release `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Release{}, &ReleaseList{})
		metav1.AddToGroupVersion(s, SchemeGroupVersion)
		return nil
	})
}
