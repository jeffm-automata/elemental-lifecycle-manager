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

package reconcilers_test

import (
	"context"
	"testing"

	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/suse/elemental-lifecycle-manager/internal/helm"
	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const l60Content = "H4sIAAAAAAAA/embedded-chart-archive"

// l60Embedded is the CRD chart's HelmChart as a node image with embedded charts creates it at first boot: the chart
// archive in spec.chartContent, no repository.
func l60Embedded(version string) *helmv1.HelmChart {
	c := l59Existing()
	c.Spec.Chart, c.Spec.Repo, c.Spec.Version, c.Spec.ChartContent = l59CRDChart, "", version, l60Content
	return c
}

// l60Run reconciles the LCM phase once against a release whose CRD chart is at l59CRDVersion. installed is the
// version Helm has installed.
func l60Run(t *testing.T, existing *helmv1.HelmChart, installed, setting string, inMirror bool) *helmv1.HelmChart {
	t.Helper()
	c := testutil.NewFakeClient(testutil.NewTestScheme(), existing)
	mockHelm := testutil.NewMockHelmClient()
	mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
		return &helm.ReleaseInfo{ChartVersion: installed, Namespace: l59Namespace, Config: map[string]any{}, Revisions: 1}, nil
	}
	r := reconcilers.NewLCMHelmReconciler(c, mockHelm)
	r.Registries = func() (*registries.Config, error) { return registries.Parse([]byte(setting)) }
	r.ChartAvailable = func(_ context.Context, ep registries.Endpoint) bool { return inMirror && ep.Ref.Name() == l59MirrorRef }
	config := testutil.NewTestConfig(testutil.WithHelmCharts(upgrade.PhaseLCM, []*upgrade.HelmChartConfig{l59CRDConfig()}))
	if _, err := r.Reconcile(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	after := &helmv1.HelmChart{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(existing), after); err != nil {
		t.Fatal(err)
	}
	return after
}

// The Helm Controller installs spec.chartContent whenever it is set. An embedded chart that the release moves to a new
// version must lose it, or the job installs the old chart again under the new version.
func TestEmbeddedChartContentIsDroppedOnANewVersion(t *testing.T) {
	after := l60Run(t, l60Embedded("0.3.1-e3p.27"), "0.3.1-e3p.27", "", false)
	if after.Spec.Version != l59CRDVersion || after.Spec.ChartContent != "" {
		t.Fatalf("new version: the embedded archive is dropped: version %s, content %q", after.Spec.Version, after.Spec.ChartContent)
	}
	if after.Spec.Chart != l59CRDChart || after.Spec.Repo != l59ChartsURL {
		t.Errorf("without a mirror the new version comes from the release's repository: %+v", after.Spec)
	}
}

// A chart embedded in the image and found in a mirror of the registry setting is taken from the mirror (L59 B2): the
// archive is dropped so that the annotation tells the truth about what the job installs.
func TestEmbeddedChartContentIsDroppedWhenTheMirrorHasTheChart(t *testing.T) {
	after := l60Run(t, l60Embedded(l59CRDVersion), l59CRDVersion, c60Registries, true)
	if after.Spec.ChartContent != "" || after.Annotations[reconcilers.ChartMirrorAnnotation] != l59Mirror {
		t.Fatalf("mirror: archive dropped, chart from the mirror: content %q, %v", after.Spec.ChartContent, after.Annotations)
	}
	if after.Spec.Chart != "oci://"+l59Mirror+"/charts/elemental-charts/"+l59CRDChart || after.Spec.DockerRegistrySecret == nil {
		t.Errorf("from the mirror with its credential: %+v", after.Spec)
	}
}

// Without a mirror, an embedded chart at the release's version is not touched: the archive stays (a cluster without a
// way out installs from nothing else).
func TestEmbeddedChartContentStaysWithoutAMirror(t *testing.T) {
	after := l60Run(t, l60Embedded(l59CRDVersion), l59CRDVersion, "", false)
	if after.Spec.ChartContent != l60Content || after.Spec.Repo != "" {
		t.Errorf("no mirror, same version: untouched: %+v", after.Spec)
	}

	after = l60Run(t, l60Embedded(l59CRDVersion), l59CRDVersion, c60Registries, false)
	if after.Spec.ChartContent != l60Content {
		t.Errorf("a mirror that lacks the chart: the archive stays: %+v", after.Spec)
	}
}

// Only the values change (same version, no mirror): the job runs again with the archive it has, which is the chart of
// that version.
func TestEmbeddedChartContentStaysWhenOnlyTheValuesChange(t *testing.T) {
	existing := l60Embedded(l59CRDVersion)
	existing.Spec.Values = &apiextensionsv1.JSON{Raw: []byte(`{"stale":true}`)}
	after := l60Run(t, existing, l59CRDVersion, "", false)
	if after.Spec.Values != nil {
		t.Fatalf("the values were updated (test premise): %s", after.Spec.Values.Raw)
	}
	if after.Spec.ChartContent != l60Content {
		t.Errorf("same version, no mirror: the archive stays: %+v", after.Spec)
	}
}
