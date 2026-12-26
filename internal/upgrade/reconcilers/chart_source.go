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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
)

const (
	// ChartMirrorAnnotation on a HelmChart names the mirror the Lifecycle Manager takes the chart from (the cluster's
	// registry setting). Without it the chart comes from the repository the release names.
	ChartMirrorAnnotation = "lifecycle.suse.com/chart-mirror"

	// registrySecretPrefix starts the name of the Secret (type kubernetes.io/dockerconfigjson, namespace kube-system)
	// that holds the credential of a mirror host for the Helm Controller's job.
	registrySecretPrefix = "elemental-registry-"
)

var secretNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// registrySecretName is the name of the Secret with the credential of a mirror host.
func registrySecretName(host string) string {
	return strings.Trim(registrySecretPrefix+secretNameChars.ReplaceAllString(strings.ToLower(host), "-"), "-")
}

// chartInMirror reports whether the chart's reference can be read at a mirror endpoint.
func chartInMirror(ctx context.Context, ep registries.Endpoint) bool {
	opts, err := ep.Options(ctx)
	if err != nil {
		return false
	}
	if _, err = remote.Head(ep.Ref, opts...); err != nil {
		_, err = remote.Get(ep.Ref, opts...)
	}
	return err == nil
}

// applyChartSource takes the chart from the cluster's registry setting when a mirror of it has the chart: the
// HelmChart then names the chart's OCI reference in the mirror (spec.chart and spec.version, no spec.repo), with
// plain HTTP, the TLS setting and a Secret with the credential of the mirror host as the registries file states
// them. Otherwise the chart comes from the repository the release names, and what an earlier mirror set is undone.
//
// The Helm Controller does not read the nodes' registries.yaml (it pulls a chart from the URL it is given), so without
// this the charts of an upgrade came from the public repositories even where every image came from the mirror.
func (r *HelmReconciler) applyChartSource(ctx context.Context, chartConfig *upgrade.HelmChartConfig, helmChart *helmv1.HelmChart) error {
	loadRegistries := r.Registries
	if loadRegistries == nil {
		loadRegistries = registries.FromEnv
	}
	cfg, err := loadRegistries()
	if err != nil {
		return fmt.Errorf("reading the registry setting: %w", err)
	}

	var mirrored *registries.Endpoint
	if cfg.HasMirrors() {
		repoURL, err := r.resolveRepositoryURL(chartConfig)
		if err != nil {
			return fmt.Errorf("parsing repository URL for chart %q: %w", chartConfig.Chart.GetName(), err)
		}
		repoName := chartConfig.Chart.Repository
		if chartConfig.Repository != nil && chartConfig.Repository.Name != "" {
			repoName = chartConfig.Repository.Name
		}
		available := r.ChartAvailable
		if available == nil {
			available = chartInMirror
		}
		for _, ep := range cfg.ChartMirrors(repoURL, repoName, chartConfig.Chart.Chart, chartConfig.Chart.Version) {
			if available(ctx, ep) {
				mirrored = &ep
				break
			}
		}
		if mirrored == nil {
			log.FromContext(ctx).Info("The chart is not in a mirror of the registry setting: it comes from its repository",
				"chart", chartConfig.Chart.GetName(), "repository", repoURL.String())
		}
	}

	if mirrored == nil {
		if _, was := helmChart.Annotations[ChartMirrorAnnotation]; was {
			delete(helmChart.Annotations, ChartMirrorAnnotation)
			helmChart.Spec.PlainHTTP = false
			helmChart.Spec.InsecureSkipTLSVerify = false
			helmChart.Spec.DockerRegistrySecret = nil
		}
		return nil
	}

	helmChart.Spec.Chart = registries.OCIChart(*mirrored)
	helmChart.Spec.Repo = ""
	helmChart.Spec.Version = chartConfig.Chart.Version
	helmChart.Spec.PlainHTTP = mirrored.PlainHTTP
	helmChart.Spec.InsecureSkipTLSVerify = mirrored.InsecureSkipVerify
	helmChart.Spec.DockerRegistrySecret = nil
	if mirrored.Auth != nil {
		secret, err := r.ensureRegistrySecret(ctx, *mirrored)
		if err != nil {
			return err
		}
		helmChart.Spec.DockerRegistrySecret = &corev1.LocalObjectReference{Name: secret}
	}
	metav1.SetMetaDataAnnotation(&helmChart.ObjectMeta, ChartMirrorAnnotation, mirrored.Host)
	return nil
}

// chartSourceOutdated reports whether a HelmChart that is otherwise up to date names another source than
// applyChartSource would choose for it now: a mirror of the registry setting has the chart and the HelmChart does not
// name a mirror yet, or it names one and the setting has no mirror any more. A HelmChart that names a mirror while the
// setting has mirrors is left as it is, so that the mirror is not asked again on every pass; one that names no mirror
// is compared only when the setting has mirrors, so that a cluster without one is never touched.
func (r *HelmReconciler) chartSourceOutdated(ctx context.Context, chartConfig *upgrade.HelmChartConfig, existing *helmv1.HelmChart) (bool, error) {
	loadRegistries := r.Registries
	if loadRegistries == nil {
		loadRegistries = registries.FromEnv
	}
	cfg, err := loadRegistries()
	if err != nil {
		return false, fmt.Errorf("reading the registry setting: %w", err)
	}
	_, mirrored := existing.Annotations[ChartMirrorAnnotation]
	switch {
	case mirrored && cfg.HasMirrors(), !mirrored && !cfg.HasMirrors():
		return false, nil
	case mirrored:
		// The setting has no mirror any more: the chart goes back to its repository.
		return true, nil
	}
	desired := existing.DeepCopy()
	if err := r.applyChartSource(ctx, chartConfig, desired); err != nil {
		return false, err
	}
	_, nowMirrored := desired.Annotations[ChartMirrorAnnotation]
	return nowMirrored, nil
}

// ensureRegistrySecret writes the credential of a mirror host as a docker config Secret for the Helm Controller's job
// and returns its name.
func (r *HelmReconciler) ensureRegistrySecret(ctx context.Context, ep registries.Endpoint) (string, error) {
	user, pass := ep.Auth.Username, ep.Auth.Password
	if user == "" && ep.Auth.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(ep.Auth.Auth)
		if err != nil {
			return "", fmt.Errorf("auth of registry %s is not base64: %w", ep.Host, err)
		}
		user, pass, _ = strings.Cut(string(decoded), ":")
	}
	entry := map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))}
	if user != "" {
		entry["username"], entry["password"] = user, pass
	}
	if ep.Auth.IdentityToken != "" {
		entry["identitytoken"] = ep.Auth.IdentityToken
	}
	config, err := json.Marshal(map[string]any{"auths": map[string]any{ep.Host: entry}})
	if err != nil {
		return "", err
	}

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: registrySecretName(ep.Host), Namespace: HelmChartNamespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels["app.kubernetes.io/managed-by"] = "elemental-lifecycle-manager"
		secret.Type = corev1.SecretTypeDockerConfigJson
		secret.Data = map[string][]byte{corev1.DockerConfigJsonKey: config}
		return nil
	}); err != nil {
		return "", fmt.Errorf("writing the credential of registry %s for the Helm Controller: %w", ep.Host, err)
	}
	return secret.Name, nil
}
