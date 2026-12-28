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
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/controller-runtime/pkg/log"

	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/helm"
	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

const (
	// HelmChartNamespace is the namespace where HelmChart resources are created.
	// The Helm Controller watches for HelmChart resources in this namespace.
	HelmChartNamespace = "kube-system"

	// failedAttemptsReported is the number of failed attempts of a chart's Job after which the chart is reported
	// as failed, for a change of the chart configuration alone and for an upgrade to a new release alike. The Helm
	// Controller retries such a Job without an end that matters (its pod restarts the container in place; the
	// Job's limit is the HelmChart's backOffLimit, by default a thousand), and the Release can not be edited while
	// the upgrade is in progress: without the report a value that the chart refuses could never be corrected
	// (L68: an upgrade that also set a cert-manager value the chart's schema refuses stayed in progress).
	failedAttemptsReported = 2

	// previousJobAnnotation holds the UID of the Job the Helm Controller ran for the previous HelmChart spec.
	// The Helm Controller reuses Job names, so this tells the old Job apart from its replacement.
	previousJobAnnotation = "lifecycle.suse.com/previous-job-uid"
)

// chartUpgradeResult holds the result of a chart upgrade attempt.
type chartUpgradeResult struct {
	chartName string
	state     helm.ChartState
	// detail says why the chart is in its state, when there is something to say.
	detail string
}

// JobFailureReader returns how many attempts of a Job have failed, restarts of its container in place included,
// and what the newest of them reported (an empty text when that is not known).
type JobFailureReader func(ctx context.Context, job *batchv1.Job) (attempts int32, reason string)

// HelmReconciler reconciles HelmChart resources for Helm chart deployments.
type HelmReconciler struct {
	client.Client
	helmClient helm.Client
	// releaseName is the name of the Release resource managing these charts
	releaseName string
	// releaseVersion is the target release version
	releaseVersion string
	// strict defines if the reconciler should fail on upgrade of a chart
	strict bool
	// phase is the upgrade phase that this reconciler serves
	phase upgrade.Phase
	// componentsOnly is set while the configuration of the charts is reconciled without an upgrade of the
	// release version, see upgrade.Config.
	componentsOnly bool
	// JobFailure reads the reason of a failed chart Job. Optional.
	JobFailure JobFailureReader
	// Registries reads the cluster's registry setting (C60). Optional: the file that registries.FileEnv names.
	Registries func() (*registries.Config, error)
	// ChartAvailable reports whether a chart is at a mirror endpoint (C60). Optional: a read of the registry.
	ChartAvailable func(ctx context.Context, ep registries.Endpoint) bool
}

// NewPriorityHelmReconciler returns a Helm reconciler that handles the upgrade for charts from the priority upgrade phase.
func NewPriorityHelmReconciler(c client.Client, h helm.Client) *HelmReconciler {
	return &HelmReconciler{Client: c, helmClient: h, phase: upgrade.PhasePriorityHelmCharts, strict: true}
}

// NewStandardHelmReconciler returns a Helm reconciler that handles the upgrade for charts from the standard upgrade phase.
func NewStandardHelmReconciler(c client.Client, h helm.Client) *HelmReconciler {
	return &HelmReconciler{Client: c, helmClient: h, phase: upgrade.PhaseHelmCharts}
}

// NewLCMHelmReconciler returns a Helm reconciler that handles the upgrade for charts from the Elemental Lifecycle Manager upgrade phase.
func NewLCMHelmReconciler(c client.Client, h helm.Client) *HelmReconciler {
	return &HelmReconciler{Client: c, helmClient: h, phase: upgrade.PhaseLCM, strict: true}
}

func (r *HelmReconciler) Phase() upgrade.Phase {
	return r.phase
}

func (r *HelmReconciler) Reconcile(ctx context.Context, config *upgrade.Config) (*upgrade.PhaseStatus, error) {
	if config == nil {
		return r.Phase().SkippedStatus(), nil
	}

	charts := config.HelmCharts[r.phase]
	if len(charts) == 0 {
		return r.Phase().SkippedStatus(), nil
	}

	r.componentsOnly = config.ComponentsOnly

	return r.reconcileHelmCharts(ctx, config.ReleaseNamespacedName.Name, config.ReleaseVersion, charts)
}

// reconcileHelmCharts ensures the HelmChart resources exist and are up to date.
// Only charts that are already installed on the cluster will be upgraded.
// Charts are processed in dependency order.
func (r *HelmReconciler) reconcileHelmCharts(ctx context.Context, releaseName, releaseVersion string, chartConfigs []*upgrade.HelmChartConfig) (*upgrade.PhaseStatus, error) {
	logger := log.FromContext(ctx)

	// Store release context for labeling HelmChart resources
	r.releaseName = releaseName
	r.releaseVersion = releaseVersion

	logger.Info("Reconciling Helm charts", "count", len(chartConfigs))

	var results []chartUpgradeResult
	for _, chartConfig := range chartConfigs {
		chartName := chartConfig.Chart.GetName()
		state, detail, err := r.reconcileChart(ctx, chartConfig)
		if err != nil {
			return &upgrade.PhaseStatus{
				State:   lifecyclev1alpha1.UpgradeFailed,
				Message: fmt.Sprintf("Failed to reconcile chart %s: %v", chartName, err),
			}, err
		}

		results = append(results, chartUpgradeResult{
			chartName: chartName,
			state:     state,
			detail:    detail,
		})

		// If a chart is in progress, we need to wait before processing dependents
		if state == helm.ChartStateInProgress {
			logger.Info("Chart upgrade in progress, waiting", "chart", chartName)
			break
		}

		if state == helm.ChartStateFailed && r.strict {
			// Failure in upgrading a chart should result in overall upgrade failure,
			// and prevent moving forward to any other upgrade phase
			message := fmt.Sprintf("Failed to upgrade chart %q", chartName)
			if detail != "" {
				message += ": " + detail
			}
			return &upgrade.PhaseStatus{
				State:   lifecyclev1alpha1.UpgradeFailed,
				Message: message,
			}, withDetail(fmt.Errorf("upgrading chart %q", chartName), detail)
		}
	}

	return r.aggregateResults(results, len(chartConfigs)), nil
}

// reconcileChart reconciles a single chart and returns its state, with a detail when there is one.
// If the chart is not installed on the cluster, it is skipped.
func (r *HelmReconciler) reconcileChart(ctx context.Context, chartConfig *upgrade.HelmChartConfig) (helm.ChartState, string, error) {
	logger := log.FromContext(ctx)
	chart := chartConfig.Chart
	chartName := chart.GetName()

	// Check if chart is installed on the cluster
	helmRelease, err := r.helmClient.RetrieveRelease(chartName)
	if err != nil {
		if errors.Is(err, helm.ErrReleaseNotFound) {
			logger.Info("Chart not installed on cluster, skipping", "chart", chartName)
			return helm.ChartStateNotInstalled, "", nil
		}
		return helm.ChartStateUnknown, "", fmt.Errorf("retrieving helm release: %w", err)
	}

	// Check for existing HelmChart CR
	existing := &helmv1.HelmChart{}
	err = r.Get(ctx, types.NamespacedName{
		Name:      chartName,
		Namespace: HelmChartNamespace,
	}, existing)

	if apierrors.IsNotFound(err) {
		if r.componentsOnly {
			return r.reconcileUnmanagedChartConfig(ctx, chartConfig, helmRelease)
		}

		if helmRelease.ChartVersion == chart.Version {
			logger.Info("Chart already at target version", "chart", chartName, "version", chart.Version)
			return helm.ChartStateVersionAlreadyInstalled, "", nil
		}

		// Create new HelmChart CR from existing release
		logger.Info("Creating HelmChart CR for upgrade", "chart", chartName,
			"currentVersion", helmRelease.ChartVersion,
			"targetVersion", chart.Version)
		return helm.ChartStateInProgress, "", r.createHelmChartFromRelease(ctx, chartConfig, helmRelease)
	}

	if err != nil {
		return helm.ChartStateUnknown, "", fmt.Errorf("getting HelmChart: %w", err)
	}

	if r.componentsOnly && existing.Spec.Version != chart.Version {
		// A change of the configuration never changes the version of a chart.
		return r.versionMismatch(ctx, chartConfig, existing.Spec.Version)
	}

	update, err := r.shouldUpdateChart(existing, chartConfig)
	if err != nil {
		return helm.ChartStateUnknown, "", fmt.Errorf("checking whether chart update is necessary: %w", err)
	}

	if update {
		logger.Info("Updating HelmChart", "chart", chartName,
			"currentVersion", existing.Spec.Version,
			"targetVersion", chart.Version)
		return helm.ChartStateInProgress, "", r.updateHelmChart(ctx, chartConfig, existing)
	}

	// A chart whose version and values stay the same still has to come from the mirror once the registry setting has
	// one with the chart (L58: the CRD chart kept its repository while the Lifecycle Manager chart was moved). The
	// Helm Controller runs a chart's job again whenever its job template changes, as an RKE2 upgrade does.
	outdated, err := r.chartSourceOutdated(ctx, chartConfig, existing)
	if err != nil {
		return helm.ChartStateUnknown, "", fmt.Errorf("checking the source of chart %q: %w", chartName, err)
	}
	if outdated {
		logger.Info("Updating the source of HelmChart to the registry setting", "chart", chartName, "version", chart.Version)
		return helm.ChartStateInProgress, "", r.updateHelmChart(ctx, chartConfig, existing)
	}

	if r.componentsOnly {
		// With the failure policy retry the job of the Helm Controller ends without an error when "helm upgrade"
		// has failed, and is started again, every minute. What Helm recorded for the release is what tells.
		if detail, failed := failedWithValuesOf(existing, helmRelease); failed {
			return helm.ChartStateFailed, detail, nil
		}
	}

	// HelmChart exists with target version, check job status
	return r.evaluateHelmChartJobStatus(ctx, existing)
}

const (
	// helmStatusFailed is the status Helm records for a revision whose installation or upgrade failed.
	helmStatusFailed = "failed"
	// helmFailureMaxLength is the longest description of a failed revision that is reported.
	helmFailureMaxLength = 600
)

// failedWithValuesOf reports whether the latest revision of the Helm release has failed with the values that
// the given HelmChart resource states now, and what Helm recorded about it. A failed revision with other values
// is the attempt before a correction: the job of the corrected values has not run yet. Values that come from
// Secrets are not known here, so with them every failed latest revision counts.
func failedWithValuesOf(chart *helmv1.HelmChart, release *helm.ReleaseInfo) (string, bool) {
	if release == nil || release.Status != helmStatusFailed {
		return "", false
	}

	if len(chart.Spec.ValuesSecrets) == 0 {
		stated, err := helm.MergeHelmValues(chart.Spec.ValuesContent, chart.Spec.Values)
		if err != nil || !equality.Semantic.DeepEqual(normalizeValues(stated), normalizeValues(release.Config)) {
			return "", false
		}
	}

	detail := "Helm recorded revision " + fmt.Sprint(release.Revisions) + " of the release as failed"
	if description := strings.Join(strings.Fields(release.Description), " "); description != "" {
		if len(description) > helmFailureMaxLength {
			description = description[:helmFailureMaxLength] + "…"
		}
		detail += ": " + description
	}
	return detail, true
}

// reconcileUnmanagedChartConfig handles, for a change of the configuration alone, a chart that is installed
// without a HelmChart resource. Such a chart is left as it is unless the Release configures it, and it is
// only given a HelmChart resource at the version that is installed.
func (r *HelmReconciler) reconcileUnmanagedChartConfig(ctx context.Context, chartConfig *upgrade.HelmChartConfig,
	release *helm.ReleaseInfo) (helm.ChartState, string, error) {
	chart := chartConfig.Chart

	if !chartConfig.RuntimeConfig.Configured() {
		return helm.ChartStateVersionAlreadyInstalled, "", nil
	}

	if release.ChartVersion != chart.Version {
		return r.versionMismatch(ctx, chartConfig, release.ChartVersion)
	}

	if chartConfig.RuntimeConfig.ValuesFrom.SecretRef == nil {
		desired, err := r.generateCustomValuesMap(chartConfig)
		if err != nil {
			return helm.ChartStateUnknown, "", fmt.Errorf("generating HelmChart custom values content: %w", err)
		}

		merged, err := helm.MergeHelmValues(release.Config, desired)
		if err != nil {
			return helm.ChartStateUnknown, "", fmt.Errorf("merging HelmChart values: %w", err)
		}

		if equality.Semantic.DeepEqual(normalizeValues(merged), normalizeValues(release.Config)) {
			return helm.ChartStateVersionAlreadyInstalled, "", nil
		}
	}

	log.FromContext(ctx).Info("Creating HelmChart CR for a change of the chart configuration",
		"chart", chart.GetName(), "version", chart.Version)
	return helm.ChartStateInProgress, "", r.createHelmChartFromRelease(ctx, chartConfig, release)
}

// versionMismatch reports a chart that is not installed at the version of the release while only the
// configuration of the charts is reconciled. The chart is not touched. It is a failure only when the Release
// configures the chart, because that configuration can not be applied.
func (r *HelmReconciler) versionMismatch(ctx context.Context, chartConfig *upgrade.HelmChartConfig, installed string) (helm.ChartState, string, error) {
	chart := chartConfig.Chart
	log.FromContext(ctx).Info("Chart is not at the version of the release, leaving it as it is",
		"chart", chart.GetName(), "installedVersion", installed, "releaseVersion", chart.Version)

	if !chartConfig.RuntimeConfig.Configured() {
		return helm.ChartStateVersionAlreadyInstalled, "", nil
	}

	return helm.ChartStateFailed, fmt.Sprintf("the chart is installed at version %s and the release has version %s: "+
		"its configuration is not changed without an upgrade of the chart", installed, chart.Version), nil
}

// normalizeValues returns the given values the way they read after a JSON round trip, so that values
// from different sources compare equal when they mean the same.
func normalizeValues(values map[string]any) map[string]any {
	if len(values) == 0 {
		return nil
	}

	raw, err := json.Marshal(values)
	if err != nil {
		return values
	}

	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return values
	}
	return out
}

// withDetail adds a detail to the given error when there is one.
func withDetail(err error, detail string) error {
	if detail == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, detail)
}

// createHelmChartFromRelease creates a HelmChart CR from an existing Helm release.
func (r *HelmReconciler) createHelmChartFromRelease(ctx context.Context, chartConfig *upgrade.HelmChartConfig, release *helm.ReleaseInfo) error {
	helmChart, err := r.buildHelmChart(ctx, chartConfig, release.Namespace)
	if err != nil {
		return fmt.Errorf("building HelmChart: %w", err)
	}

	// Merge custom helm release values with any values defined during the build of the HelmChart resource.
	mergedValues, err := helm.MergeHelmValues(release.Config, helmChart.Spec.ValuesContent)
	if err != nil {
		return fmt.Errorf("merging HelmChart values: %w", err)
	}

	if mergedValues != nil {
		rawValues, err := yaml.Marshal(mergedValues)
		if err != nil {
			return fmt.Errorf("marshaling HelmChart values: %w", err)
		}
		helmChart.Spec.ValuesContent = string(rawValues)
	}

	if r.componentsOnly {
		// See updateHelmChart.
		helmChart.Spec.FailurePolicy = helmv1.FailurePolicyRetry
	}

	return r.Create(ctx, helmChart)
}

// updateHelmChart updates an existing HelmChart CR to trigger an upgrade.
func (r *HelmReconciler) updateHelmChart(ctx context.Context, chartConfig *upgrade.HelmChartConfig, existing *helmv1.HelmChart) error {
	chart := chartConfig.Chart
	repoURL, err := r.resolveRepositoryURL(chartConfig)
	if err != nil {
		return fmt.Errorf("parsing repository URL for chart %q: %w", chart.GetName(), err)
	}

	// Ensure labels are set for Release tracking
	if existing.Labels == nil {
		existing.Labels = make(map[string]string)
	}
	existing.Labels[lifecyclev1alpha1.ReleaseNameLabel] = r.releaseName
	existing.Labels[lifecyclev1alpha1.ReleaseVersionLabel] = lifecyclev1alpha1.SanitizeVersion(r.releaseVersion)

	if name := existing.Status.JobName; name != "" {
		job := &batchv1.Job{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: HelmChartNamespace}, job); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("retrieving current job: %w", err)
		}
		metav1.SetMetaDataAnnotation(&existing.ObjectMeta, previousJobAnnotation, string(job.UID))
	}

	sameVersion := existing.Spec.Version == chart.Version
	existing.Spec.Version = chart.Version
	if repoURL.Scheme == "oci" {
		// HelmChart's referencing OCI images expect the full OCI reference to be
		// specified under Spec.Chart and for Spec.Repo to be empty.
		existing.Spec.Chart = fmt.Sprintf("%s/%s", strings.TrimSuffix(repoURL.String(), "/"), chart.Chart)
		existing.Spec.Repo = ""
	} else {
		existing.Spec.Chart = chart.Chart
		existing.Spec.Repo = repoURL.String()
	}

	if err := r.applyChartSource(ctx, chartConfig, existing); err != nil {
		return fmt.Errorf("choosing the source of chart %q: %w", chart.GetName(), err)
	}
	dropOutdatedChartContent(existing, sameVersion)

	if err := r.resolveHelmChartValues(existing, chartConfig); err != nil {
		return fmt.Errorf("resolving HelmChart values: %w", err)
	}

	if r.componentsOnly && retryInsteadOf(existing.Spec.FailurePolicy) {
		// The default of the Helm Controller uninstalls a chart whose upgrade has failed and installs it again.
		// A configuration that the chart does not accept must not take the chart away: the upgrade is tried
		// again when the configuration changes.
		previous := existing.Spec.FailurePolicy
		existing.Spec.FailurePolicy = helmv1.FailurePolicyRetry

		err := r.Update(ctx, existing)
		if !apierrors.IsInvalid(err) {
			return err
		}

		// A Helm Controller that does not know the policy yet: the chart keeps the policy it has.
		log.FromContext(ctx).Info("The HelmChart resource was not accepted with the failure policy retry, updating it without",
			"chart", chart.GetName(), "error", err.Error())
		existing.Spec.FailurePolicy = previous
	}

	return r.Update(ctx, existing)
}

// dropOutdatedChartContent removes the chart archive that an image embedded in the HelmChart (spec.chartContent,
// written by "elemental3 customize --embed-charts" or "--airgap") when it no longer is the chart to install. The Helm
// Controller's job installs spec.chartContent whenever it is set, whatever spec.chart, spec.repo and spec.version say:
// kept at an upgrade, it would install the old chart again under the new version. It is removed when the version
// changes, or when the chart is now taken from a mirror of the registry setting. It is kept when only the values change
// and no mirror has the chart: it is the chart of that version, and a cluster without a way out still has it.
func dropOutdatedChartContent(chart *helmv1.HelmChart, sameVersion bool) {
	if chart.Spec.ChartContent == "" {
		return
	}
	if _, fromMirror := chart.Annotations[ChartMirrorAnnotation]; sameVersion && !fromMirror {
		return
	}
	chart.Spec.ChartContent = ""
}

// retryInsteadOf reports whether a chart with the given failure policy gets the policy "retry" when its
// configuration alone is changed. That is so for no policy and for "reinstall": the schema of the HelmChart
// resource fills in "reinstall" when nothing is stated, so a stated "reinstall" can not be told from the default.
// "abort" is always a choice and is kept.
func retryInsteadOf(policy helmv1.FailurePolicy) bool {
	return policy == "" || policy == helmv1.FailurePolicyReinstall
}

// buildHelmChart creates a HelmChart resource from the manifest chart definition.
func (r *HelmReconciler) buildHelmChart(ctx context.Context, chartConfig *upgrade.HelmChartConfig, targetNamespace string) (*helmv1.HelmChart, error) {
	chart := chartConfig.Chart
	name := chart.GetName()
	repoURL, err := r.resolveRepositoryURL(chartConfig)
	if err != nil {
		return nil, fmt.Errorf("parsing repository URL for chart %q: %w", chart.GetName(), err)
	}

	if targetNamespace == "" {
		targetNamespace = chart.Namespace
	}

	backoffLimit := int32(6)

	helmChart := &helmv1.HelmChart{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "helm.cattle.io/v1",
			Kind:       "HelmChart",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: HelmChartNamespace,
			Labels: map[string]string{
				lifecyclev1alpha1.ReleaseNameLabel:    r.releaseName,
				lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(r.releaseVersion),
			},
		},
		Spec: helmv1.HelmChartSpec{
			Version:         chart.Version,
			TargetNamespace: targetNamespace,
			BackOffLimit:    &backoffLimit,
		},
	}

	if repoURL.Scheme == "oci" {
		// HelmChart's referencing OCI images expect the full OCI reference to be
		// specified under Spec.Chart and for Spec.Repo to be empty.
		helmChart.Spec.Chart = fmt.Sprintf("%s/%s", strings.TrimSuffix(repoURL.String(), "/"), chart.Chart)
		helmChart.Spec.Repo = ""
	} else {
		helmChart.Spec.Chart = chart.Chart
		helmChart.Spec.Repo = repoURL.String()
	}

	if err := r.applyChartSource(ctx, chartConfig, helmChart); err != nil {
		return nil, fmt.Errorf("choosing the source of chart %q: %w", chart.GetName(), err)
	}

	if err := r.resolveHelmChartValues(helmChart, chartConfig); err != nil {
		return nil, fmt.Errorf("resolving HelmChart values: %w", err)
	}

	return helmChart, nil
}

// resolveRepositoryURL resolves and parses the repository URL for a chart.
func (r *HelmReconciler) resolveRepositoryURL(chartConfig *upgrade.HelmChartConfig) (*url.URL, error) {
	repositoryURL := chartConfig.Chart.Repository

	if chartConfig.Repository != nil {
		repositoryURL = chartConfig.Repository.URL
	}

	return url.Parse(repositoryURL)
}

// evaluateHelmChartJobStatus checks the status of the Helm upgrade job.
func (r *HelmReconciler) evaluateHelmChartJobStatus(ctx context.Context, chart *helmv1.HelmChart) (helm.ChartState, string, error) {
	if chart.Status.JobName == "" {
		return helm.ChartStateInProgress, "", nil
	}

	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      chart.Status.JobName,
		Namespace: HelmChartNamespace,
	}, job); err != nil {
		if apierrors.IsNotFound(err) {
			// The Helm Controller sets no TTL on its Jobs and only deletes them when they need to be replaced.
			// A manually deleted job will have the controller recreate the Job, so a missing Job should be
			// reported as 'InProgress'.
			return helm.ChartStateInProgress, "", nil
		}
		return helm.ChartStateUnknown, "", err
	}

	if uid, ok := chart.Annotations[previousJobAnnotation]; ok && string(job.UID) == uid {
		// The Job that handled the previous HelmChrat upgrade has not yet been replaced.
		return helm.ChartStateInProgress, "", nil
	}

	// Check job conditions
	idx := slices.IndexFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Status == corev1.ConditionTrue &&
			(condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed)
	})

	if idx == -1 {
		attempts, reason := r.jobFailure(ctx, job)
		attempts = max(attempts, job.Status.Failed)
		if attempts < failedAttemptsReported {
			return helm.ChartStateInProgress, "", nil
		}

		// The Job is still retried, and is looked at again: when it succeeds after all, so does the chart.
		detail := fmt.Sprintf("%d attempts of the Helm job have failed", attempts)
		if reason != "" {
			detail += ": " + reason
		}
		return helm.ChartStateFailed, detail, nil
	}

	if job.Status.Conditions[idx].Type == batchv1.JobComplete {
		return helm.ChartStateSucceeded, "", nil
	}

	_, reason := r.jobFailure(ctx, job)
	return helm.ChartStateFailed, reason, nil
}

// jobFailure returns the failed attempts of the given Job and what the newest reported, as far as that can be read.
func (r *HelmReconciler) jobFailure(ctx context.Context, job *batchv1.Job) (int32, string) {
	if r.JobFailure == nil {
		return 0, ""
	}
	return r.JobFailure(ctx, job)
}

// aggregateResults aggregates chart upgrade results into a single PhaseStatus.
func (r *HelmReconciler) aggregateResults(results []chartUpgradeResult, totalCharts int) *upgrade.PhaseStatus {
	if len(results) == 0 {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeSucceeded,
			Message: "No Helm charts to reconcile",
		}
	}

	var failed, inProgress, succeeded, skipped int
	var failedChart, failedDetail string

	for _, result := range results {
		switch result.state {
		case helm.ChartStateFailed:
			failed++
			if failedChart == "" {
				failedChart = result.chartName
				failedDetail = result.detail
			}
		case helm.ChartStateInProgress:
			inProgress++
		case helm.ChartStateSucceeded, helm.ChartStateVersionAlreadyInstalled:
			succeeded++
		case helm.ChartStateNotInstalled:
			skipped++
		}
	}

	if failed > 0 {
		message := fmt.Sprintf("Chart %s upgrade failed", failedChart)
		if failedDetail != "" {
			message += ": " + failedDetail
		}
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeFailed,
			Message: message,
		}
	}

	if inProgress > 0 {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeInProgress,
			Message: fmt.Sprintf("Helm charts in progress (%d/%d completed, %d skipped)", succeeded, totalCharts-skipped, skipped),
		}
	}

	if succeeded == 0 && skipped == totalCharts {
		return &upgrade.PhaseStatus{
			State:   lifecyclev1alpha1.UpgradeSucceeded,
			Message: "All Helm charts skipped (not installed on cluster)",
		}
	}

	return &upgrade.PhaseStatus{
		State:   lifecyclev1alpha1.UpgradeSucceeded,
		Message: fmt.Sprintf("All %d Helm charts upgraded successfully (%d skipped)", succeeded, skipped),
	}
}

// resolveHelmChartValues resolves the values of the given HelmChart based on the specified incoming configuration.
func (r *HelmReconciler) resolveHelmChartValues(chart *helmv1.HelmChart, incomingConfig *upgrade.HelmChartConfig) error {
	incomingValues, err := r.generateCustomValuesMap(incomingConfig)
	if err != nil {
		return fmt.Errorf("generating HelmChart custom values content: %w", err)
	}

	// Clear the value state. Doing this will ensure that only data provided from the Release
	// resource will be persisted.
	chart.Spec.Values = nil
	if incomingValues != nil {
		rawValues, err := json.Marshal(incomingValues)
		if err != nil {
			return fmt.Errorf("marshaling HelmChart custom values content: %w", err)
		}
		chart.Spec.Values = &apiextensionsv1.JSON{Raw: rawValues}
	}

	// Clear the value secrets state. Doing this will ensure that only data provided from the Release
	// resource will be persisted.
	chart.Spec.ValuesSecrets = nil
	if incomingSecret := incomingConfig.RuntimeConfig.ValuesFrom.SecretRef; incomingSecret != nil {
		chart.Spec.ValuesSecrets = []helmv1.SecretSpec{{Name: incomingSecret.Name, Keys: incomingSecret.Keys}}
	}

	return nil
}

// generateCustomValuesMap generates a custom chart values map from the specified chart configuration.
// Returns nil if there are no custom chart values for the chart config.
func (r *HelmReconciler) generateCustomValuesMap(config *upgrade.HelmChartConfig) (map[string]any, error) {
	// Merge custom values defined in the release manifest with values defined at runtime
	// with runtime values taking precedence.
	return helm.MergeHelmValues(config.Chart.Values, config.RuntimeConfig.Values)
}

// shouldUpdateChart determines whether the existing chart needs to be updated based on the incoming chart configuration.
func (r *HelmReconciler) shouldUpdateChart(existing *helmv1.HelmChart, incomingConfig *upgrade.HelmChartConfig) (bool, error) {
	// Mismatch between existing and incoming chart version.
	if existing.Spec.Version != incomingConfig.Chart.Version {
		return true, nil
	}

	// Construct the custom values for this chart.
	incomingValues, err := r.generateCustomValuesMap(incomingConfig)
	if err != nil {
		return false, fmt.Errorf("generating HelmChart custom values content: %w", err)
	}

	var existingValues map[string]any
	if existing.Spec.Values != nil {
		if err := json.Unmarshal(existing.Spec.Values.Raw, &existingValues); err != nil {
			return false, fmt.Errorf("unmarshaling existing HelmChart values: %w", err)
		}
	}

	// Mismatch between existing and incoming chart custom values.
	if !equality.Semantic.DeepEqual(existingValues, incomingValues) {
		return true, nil
	}

	var desiredSecrets []helmv1.SecretSpec
	if secret := incomingConfig.RuntimeConfig.ValuesFrom.SecretRef; secret != nil {
		desiredSecrets = []helmv1.SecretSpec{{Name: secret.Name, Keys: secret.Keys}}
	}

	// Mismatch between existing and incoming chart custom value secrets.
	return !slices.EqualFunc(existing.Spec.ValuesSecrets, desiredSecrets, func(a, b helmv1.SecretSpec) bool {
		return a.Name == b.Name && slices.Equal(a.Keys, b.Keys)
	}), nil
}
