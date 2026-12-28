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

package upgrade

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	LCMChartName    = "elemental-lifecycle-manager"
	LCMCRDChartName = "elemental-lifecycle-manager-crds"

	// DefaultWorkerConcurrency is the number of worker nodes upgraded at the same time
	// when the Release does not specify otherwise.
	DefaultWorkerConcurrency int64 = 1
)

// Config represents a complete upgrade specification for all phases.
type Config struct {
	// ReleaseNamespacedName is the name and namespace of the Release resource.
	ReleaseNamespacedName types.NamespacedName
	// ReleaseVersion is the target release version.
	ReleaseVersion string
	// UpgradeStrategy specifies how the nodes reach the target operating system and Kubernetes versions.
	// An empty value is the same as lifecyclev1alpha1.UpgradeStrategyInPlace.
	UpgradeStrategy lifecyclev1alpha1.UpgradeStrategy
	// OnePass asks for the operating system and Kubernetes of a node to be upgraded in the same visit:
	// the node is cordoned, drained and rebooted once for both. It only applies to in place upgrades.
	// Without it the operating system of all nodes is upgraded first and Kubernetes in a second round.
	OnePass bool
	// ComponentsOnly is set when the version of the Release is applied already and only the configuration of
	// its components was changed. No node is visited: the charts whose configuration differs from what is
	// installed are brought to it, at the chart versions that they have.
	ComponentsOnly bool
	// DrainTimeout replaces the default time a node is given to evict its workloads. Zero keeps the default.
	DrainTimeout time.Duration
	// KubernetesNodeTimeout is how long the Kubernetes phase waits for one node before it fails with it
	// (ReleaseSpec.KubernetesNodeTimeout). Zero or less: no limit.
	KubernetesNodeTimeout time.Duration
	// ControlPlaneConcurrency is the number of control plane nodes upgraded at the same time. Values below 2
	// mean one at a time.
	ControlPlaneConcurrency int64
	// RetryRequest is the value of the retry request annotation of the Release. A value that a given up plan
	// has not seen starts its retries again.
	RetryRequest string
	// AgentHandoff selects the pods that are evicted from a node that is cordoned and not drained before its
	// upgrade job reboots or restarts it (plan.Rollout.Handoff). Nil: such nodes are only cordoned. It is a setting
	// of the Lifecycle Manager, not of the Release.
	AgentHandoff *metav1.LabelSelector
	// AgentHandoffTimeout bounds the evictions of AgentHandoff. Zero means plan.DefaultHandoffTimeout.
	AgentHandoffTimeout time.Duration
	// ReleaseManifest is the URI of the release manifest of the Release (registry and version). The OS plans pass
	// it to the tool, which records it in the release marker of the new snapshot.
	ReleaseManifest string
	// OSTrial makes the OS plans upgrade with the tool's trial boot, where the tool of the OS image can. A setting
	// of the Lifecycle Manager, not of the Release.
	OSTrial bool
	// OSTrialTimeout and OSTrialStable are the trial timeout and the time the health check has to hold, in
	// seconds; zero takes the defaults. OSTrialHealth replaces the health check; empty takes the default.
	OSTrialTimeout int
	OSTrialStable  int
	OSTrialHealth  string
	// OS contains all upgrade configurations related to the target operating system.
	OS *OSConfig
	// Kubernetes contains all upgrade configurations related to the target Kubernetes distribution.
	Kubernetes *KubernetesConfig
	// HelmCharts map each Helm upgrade phase to the charts that need to be upgraded as part of it, in dependency order.
	// Supported phases:
	//   - PhaseLCM: the Elemental Lifecycle Manager charts, upgraded during the self-upgrade phase.
	//   - PhasePriorityHelmCharts: charts that need to be upgraded before the standard 'OS -> K8s -> Helm' upgrade workflow.
	//   - PhaseHelmCharts: charts that need to be upgraded as part of the standard 'OS -> K8s -> Helm' upgrade workflow.
	HelmCharts map[Phase][]*HelmChartConfig
}

// OSConfig contains configurations related to a specific operating system upgrade.
type OSConfig struct {
	// Image is the target OS image.
	Image string
	// Version is the target OS version.
	Version string
	// DrainOpts specifies which nodes should be drained before upgrading the operating system.
	DrainOpts *DrainOpts
	// WorkerConcurrency specifies how many worker nodes can have their operating system upgraded at the same time.
	WorkerConcurrency int64
}

// KubernetesConfig contains configurations related to a specific target Kubernetes distribution.
type KubernetesConfig struct {
	// Image is the target Kubernetes distribution image.
	Image string
	// Version is the target Kubernetes distribution version.
	Version string
	// DrainOpts specifies which nodes should be drained before upgrading the Kubernetes distribution.
	DrainOpts *DrainOpts
	// WorkerConcurrency specifies how many worker nodes can have their Kubernetes distribution upgraded at the same time.
	WorkerConcurrency int64
}

// DrainOpts contains options for draining specific node types.
type DrainOpts struct {
	// ControlPlane specifies that control plane nodes need to be drained.
	ControlPlane bool
	// Worker specifies that worker nodes need to be drained.
	Worker bool
}

// HelmChartConfig contains the configuration for a Helm Controller HelmChart resource.
type HelmChartConfig struct {
	// Chart specifies the actual chart as defined in the target release.
	Chart *api.HelmChart
	// Repository specifies the chart repository as defined in the target release.
	Repository *api.HelmRepository
	// RuntimeConfig specifies chart configuration provided by the user at runtime.
	RuntimeConfig RuntimeHelmChartConfig
}

// RuntimeConfig specifies any upgrade configuration provided by the user at runtime.
type RuntimeConfig struct {
	DrainOpts  *DrainOpts
	HelmCharts map[string]RuntimeHelmChartConfig
	// WorkerConcurrency specifies how many worker nodes can be upgraded at the same time.
	// Values lower than 1 result in the default of one node at a time.
	WorkerConcurrency int64
	// UpgradeStrategy specifies how the nodes reach the target release. Empty means in place.
	UpgradeStrategy lifecyclev1alpha1.UpgradeStrategy
	// DrainTimeout, ControlPlaneConcurrency and RetryRequest: see Config.
	DrainTimeout            time.Duration
	ControlPlaneConcurrency int64
	RetryRequest            string
}

// ConfigError specifies an error caused by invalid upgrade configuration coming either from runtime
// or release manifest configurations.
type ConfigError string

func (c ConfigError) Error() string { return string(c) }

type RuntimeHelmChartConfig struct {
	// PriorityUpgrade specifies the upgrade priority of the chart.
	PriorityUpgrade *bool
	// Values specifies custom values provided by the user inline.
	Values *apiextensionsv1.JSON
	// ValuesFrom specifies custom values provided from a specific source (e.g. Secret).
	ValuesFrom RuntimeHelmChartValuesFrom
}

type RuntimeHelmChartValuesFrom struct {
	// SecretRef specifies a reference to a Secret where the custom chart values are provided.
	SecretRef *RuntimeSecretValueSource
}

type RuntimeSecretValueSource struct {
	// Name specifies the name of the Secret.
	Name string
	// Keys specifies the data entries containing the desired values as seen in the Secret.
	Keys []string
}

// Configured reports whether the Release gives values for the chart.
func (c RuntimeHelmChartConfig) Configured() bool {
	return (c.Values != nil && len(c.Values.Raw) != 0) || c.ValuesFrom.SecretRef != nil
}

// ReplaceNodes reports whether the nodes are replaced by an external actor instead of being upgraded in place.
func (c *Config) ReplaceNodes() bool {
	return c.UpgradeStrategy == lifecyclev1alpha1.UpgradeStrategyReplace
}

func NewConfig(manifest *resolver.ResolvedManifest, releaseVersion string, releaseNN types.NamespacedName, runtimeConfig *RuntimeConfig) (*Config, error) {
	if manifest == nil {
		return nil, fmt.Errorf("manifest is nil")
	}

	if manifest.CorePlatform == nil {
		return nil, fmt.Errorf("core platform manifest is required")
	}

	core := manifest.CorePlatform
	ref, err := name.NewTag(core.Components.OperatingSystem.Image.Base, name.WeakValidation)
	if err != nil {
		return nil, fmt.Errorf("parsing OS image %q: %w", core.Components.OperatingSystem.Image.Base, err)
	}

	workerConcurrency := max(runtimeConfig.WorkerConcurrency, DefaultWorkerConcurrency)

	config := &Config{
		ReleaseNamespacedName:   releaseNN,
		ReleaseVersion:          releaseVersion,
		UpgradeStrategy:         runtimeConfig.UpgradeStrategy,
		DrainTimeout:            runtimeConfig.DrainTimeout,
		ControlPlaneConcurrency: runtimeConfig.ControlPlaneConcurrency,
		RetryRequest:            runtimeConfig.RetryRequest,
		OS: &OSConfig{
			Image:             core.Components.OperatingSystem.Image.Base,
			Version:           ref.TagStr(),
			DrainOpts:         runtimeConfig.DrainOpts,
			WorkerConcurrency: workerConcurrency,
		},
	}

	config.Kubernetes = &KubernetesConfig{
		Image:             core.Components.Kubernetes.Image,
		Version:           core.Components.Kubernetes.Version,
		DrainOpts:         runtimeConfig.DrainOpts,
		WorkerConcurrency: workerConcurrency,
	}

	var solutionCharts *api.Helm
	if manifest.SolutionExtension != nil {
		solutionCharts = manifest.SolutionExtension.Components.Helm
	}

	config.HelmCharts, err = parseHelmCharts(core.Components.Helm, solutionCharts, runtimeConfig.HelmCharts)
	if err != nil {
		return nil, err
	}

	return config, nil
}

// NewSelfUpgradeConfig returns a trimmed upgrade config targeted specifically for the Elemental Lifecycle Manager's
// self-upgrade workflow.
func NewSelfUpgradeConfig(releaseNN types.NamespacedName, releaseVersion string, charts *api.Helm,
	runtimeCharts map[string]RuntimeHelmChartConfig) (*Config, error) {

	runtimeCharts = maps.Clone(runtimeCharts)
	maps.DeleteFunc(runtimeCharts, func(chart string, _ RuntimeHelmChartConfig) bool { return !isLCMChart(chart) })
	all, err := buildHelmChartConfig(charts, nil, runtimeCharts)
	if err != nil {
		return nil, fmt.Errorf("parsing helm chart configuration: %w", err)
	}

	lcm, err := filterWithDependencies(all, func(c *HelmChartConfig) bool { return isLCMChart(c.Chart.Chart) })
	if err != nil {
		return nil, fmt.Errorf("filtering LCM charts: %w", err)
	}

	return &Config{
		ReleaseNamespacedName: releaseNN,
		ReleaseVersion:        releaseVersion,
		HelmCharts: map[Phase][]*HelmChartConfig{
			PhaseLCM: slices.DeleteFunc(lcm, func(c *HelmChartConfig) bool { return !isLCMChart(c.Chart.Chart) }),
		},
	}, nil
}

// parseHelmCharts merges the core and solution charts with the runtime overrides, and groups them by upgrade phase.
func parseHelmCharts(core, solution *api.Helm, runtimeCharts map[string]RuntimeHelmChartConfig) (map[Phase][]*HelmChartConfig, error) {
	charts, err := buildHelmChartConfig(core, solution, runtimeCharts)
	if err != nil {
		return nil, fmt.Errorf("parsing helm chart configuration: %w", err)
	}

	grouped, err := splitHelmChartsByPriority(charts)
	if err != nil {
		return nil, fmt.Errorf("splitting helm charts by priority: %w", err)
	}

	return grouped, nil
}

// buildHelmChartConfig merges Helm configurations from the core and solution manifests with any runtime-defined overrides.
func buildHelmChartConfig(core, solution *api.Helm, runtimeConfigs map[string]RuntimeHelmChartConfig) ([]*HelmChartConfig, error) {
	chartConfig := []*HelmChartConfig{}
	unprocessedRuntimeCharts := make(map[string]struct{}, len(runtimeConfigs))
	for chart := range runtimeConfigs {
		unprocessedRuntimeCharts[chart] = struct{}{}
	}

	// Add core charts and repositories
	if core != nil {
		coreRepos := make(map[string]*api.HelmRepository, len(core.Repositories))
		for _, repo := range core.Repositories {
			coreRepos[repo.Name] = repo
		}

		for _, chart := range core.Charts {
			config := &HelmChartConfig{Chart: chart}
			if repo, ok := coreRepos[chart.Repository]; ok {
				config.Repository = repo
			}

			if rc, ok := runtimeConfigs[chart.Chart]; ok {
				config.RuntimeConfig = rc
				delete(unprocessedRuntimeCharts, chart.Chart)
			}

			chartConfig = append(chartConfig, config)
		}
	}

	// Add solution charts and repositories
	if solution != nil {
		solutionRepos := make(map[string]*api.HelmRepository, len(solution.Repositories))
		for _, repo := range solution.Repositories {
			solutionRepos[repo.Name] = repo
		}

		for _, chart := range solution.Charts {
			config := &HelmChartConfig{Chart: chart}
			if repo, ok := solutionRepos[chart.Repository]; ok {
				config.Repository = repo
			}

			if rc, ok := runtimeConfigs[chart.Chart]; ok {
				config.RuntimeConfig = rc
				delete(unprocessedRuntimeCharts, chart.Chart)
			}

			chartConfig = append(chartConfig, config)
		}

	}

	if len(unprocessedRuntimeCharts) > 0 {
		// sort unknown slice to prevent status churn
		unknown := slices.Sorted(maps.Keys(unprocessedRuntimeCharts))
		return nil, ConfigError("Unknown chart references: " + strings.Join(unknown, ", "))
	}

	if len(chartConfig) == 0 {
		return nil, nil
	}

	return chartConfig, nil
}

// splitHelmChartsByPriority groups the given charts based on their upgrade priority. Returns an error
// if a dependency cycle is detected, or nil if no charts are specified.
func splitHelmChartsByPriority(charts []*HelmChartConfig) (map[Phase][]*HelmChartConfig, error) {
	if len(charts) == 0 {
		return nil, nil
	}

	priority, err := filterWithDependencies(charts, isPriorityChart)
	if err != nil {
		return nil, fmt.Errorf("filtering priority charts: %w", err)
	}

	standard, err := filterWithDependencies(charts, func(c *HelmChartConfig) bool { return !isPriorityChart(c) })
	if err != nil {
		return nil, fmt.Errorf("filtering standard charts: %w", err)
	}

	// The LCM chart is handled by the special self-upgrade workflow, so it should not be
	// part of neither the priority nor standard upgrade phases.
	priority = slices.DeleteFunc(priority, func(c *HelmChartConfig) bool { return isLCMChart(c.Chart.Chart) })

	// Charts in the priority phase are already upgraded when the standard phase runs, so
	// make sure they are not needlessly added in the standard phase as well.
	inPriority := make(map[string]bool, len(priority))
	for _, c := range priority {
		inPriority[c.Chart.GetName()] = true
	}

	standard = slices.DeleteFunc(standard, func(c *HelmChartConfig) bool {
		return isLCMChart(c.Chart.Chart) || inPriority[c.Chart.GetName()]
	})

	return map[Phase][]*HelmChartConfig{
		PhasePriorityHelmCharts: priority,
		PhaseHelmCharts:         standard,
	}, nil
}

func isLCMChart(chart string) bool {
	return chart == LCMChartName || chart == LCMCRDChartName
}

func isPriorityChart(c *HelmChartConfig) bool {
	if c.RuntimeConfig.PriorityUpgrade != nil {
		return *c.RuntimeConfig.PriorityUpgrade
	}
	return c.Chart.PriorityUpgrade
}

// filterWithDependencies returns the charts selected by 'choose', together with their dependencies.
// The returned charts are ordered with dependencies always coming before their dependent charts.
// Returns an error on circular chart dependencies.
func filterWithDependencies(charts []*HelmChartConfig, choose func(*HelmChartConfig) bool) ([]*HelmChartConfig, error) {
	chartMap := make(map[string]*HelmChartConfig, len(charts))
	for _, c := range charts {
		chartMap[c.Chart.GetName()] = c
	}

	var ordered []*HelmChartConfig
	visited, inProgress := make(map[string]bool), make(map[string]bool)

	var visit func(c *HelmChartConfig) error
	visit = func(c *HelmChartConfig) error {
		name := c.Chart.GetName()
		if visited[name] {
			return nil
		}
		if inProgress[name] {
			return ConfigError("circular dependency detected involving chart " + name)
		}

		inProgress[name] = true
		for _, dep := range c.Chart.DependsOn {
			if d, ok := chartMap[dep.Name]; ok && dep.Type == api.DependencyTypeHelm {
				if err := visit(d); err != nil {
					return err
				}
			}
		}
		inProgress[name] = false

		visited[name] = true
		ordered = append(ordered, c)
		return nil
	}

	for _, c := range charts {
		if !choose(c) {
			continue
		}

		if err := visit(c); err != nil {
			return nil, err
		}
	}

	return ordered, nil
}
