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
	"github.com/suse/elemental/v3/pkg/manifest/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/helm"
	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	l59CRDChart   = "elemental-lifecycle-manager-crds"
	l59CRDVersion = "0.3.1-e3p.28"
	l59ChartsURL  = "http://charts.lab.example/elemental"
	l59Namespace  = "elemental-system"
	l59Mirror     = "mirror.example:5000"
	l59MirrorRef  = "mirror.example:5000/charts/elemental-charts/elemental-lifecycle-manager-crds:0.3.1-e3p.28"
)

func l59CRDConfig() *upgrade.HelmChartConfig {
	return &upgrade.HelmChartConfig{
		Chart:      &api.HelmChart{Chart: l59CRDChart, Version: l59CRDVersion, Namespace: l59Namespace, Repository: "elemental-charts"},
		Repository: &api.HelmRepository{Name: "elemental-charts", URL: l59ChartsURL},
	}
}

// l59Existing is the CRD chart's HelmChart as the cluster has it: at the release's version, with no values, from the
// chart repository the release names (L58, B2).
func l59Existing() *helmv1.HelmChart {
	return &helmv1.HelmChart{ObjectMeta: metav1.ObjectMeta{Name: l59CRDChart, Namespace: reconcilers.HelmChartNamespace},
		Spec: helmv1.HelmChartSpec{Chart: l59CRDChart, Repo: l59ChartsURL, Version: l59CRDVersion, TargetNamespace: l59Namespace}}
}

// l59Run reconciles the LCM phase (where the CRD chart is) once, with the given registry setting and mirror content,
// and returns the phase state, the HelmChart afterwards and how often the mirror was asked.
func l59Run(t *testing.T, existing *helmv1.HelmChart, setting string, inMirror bool) (string, *helmv1.HelmChart, int) {
	t.Helper()
	c := testutil.NewFakeClient(testutil.NewTestScheme(), existing)
	mockHelm := testutil.NewMockHelmClient()
	mockHelm.RetrieveReleaseFn = func(string) (*helm.ReleaseInfo, error) {
		return &helm.ReleaseInfo{ChartVersion: l59CRDVersion, Namespace: l59Namespace, Config: map[string]any{}, Revisions: 1}, nil
	}
	r := reconcilers.NewLCMHelmReconciler(c, mockHelm)
	asked := 0
	r.Registries = func() (*registries.Config, error) { return registries.Parse([]byte(setting)) }
	r.ChartAvailable = func(_ context.Context, ep registries.Endpoint) bool {
		asked++
		return inMirror && ep.Ref.Name() == l59MirrorRef
	}
	config := testutil.NewTestConfig(testutil.WithHelmCharts(upgrade.PhaseLCM, []*upgrade.HelmChartConfig{l59CRDConfig()}))
	status, err := r.Reconcile(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	after := &helmv1.HelmChart{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(existing), after); err != nil {
		t.Fatal(err)
	}
	return status.State, after, asked
}

// L58, B2: the CRD chart's version and values did not change, so its HelmChart was never updated and kept the chart
// repository while the Lifecycle Manager chart was moved to the mirror. Now an unchanged chart is moved too, once.
func TestAnUnchangedChartIsMovedToTheMirror(t *testing.T) {
	state, after, _ := l59Run(t, l59Existing(), c60Registries, true)
	if after.Spec.Chart != "oci://"+l59Mirror+"/charts/elemental-charts/"+l59CRDChart || after.Spec.Repo != "" || after.Spec.Version != l59CRDVersion {
		t.Fatalf("the unchanged chart comes from the mirror: %+v", after.Spec)
	}
	if after.Annotations[reconcilers.ChartMirrorAnnotation] != l59Mirror || after.Spec.DockerRegistrySecret == nil {
		t.Errorf("annotation and credential: %v %+v", after.Annotations, after.Spec)
	}
	if state != lifecyclev1alpha1.UpgradeInProgress {
		t.Errorf("its job runs again from the mirror: in progress, got %s", state)
	}
}

// Without a mirror in the setting, an unchanged chart is not touched and no mirror is asked; a chart the mirror does
// not have stays at its repository.
func TestAnUnchangedChartStaysWithoutAMirrorThatHasIt(t *testing.T) {
	_, after, asked := l59Run(t, l59Existing(), "", true)
	if after.Spec.Chart != l59CRDChart || after.Spec.Repo != l59ChartsURL || asked != 0 || len(after.Annotations) != 0 {
		t.Errorf("no setting: untouched (not even the job annotation of an update), nothing asked: %+v %v asked=%d", after.Spec, after.Annotations, asked)
	}

	_, after, asked = l59Run(t, l59Existing(), c60Registries, false)
	if after.Spec.Chart != l59CRDChart || after.Spec.Repo != l59ChartsURL || asked == 0 {
		t.Errorf("not in the mirror: stays at its repository: %+v asked=%d", after.Spec, asked)
	}
}

// A chart moved already is not checked against the mirror again on every pass; when the setting has no mirror any
// more, it goes back to its repository.
func TestAMovedChartIsLeftAloneAndGoesBackWithoutAMirror(t *testing.T) {
	moved := l59Existing()
	moved.Annotations = map[string]string{reconcilers.ChartMirrorAnnotation: l59Mirror}
	moved.Spec.Chart, moved.Spec.Repo, moved.Spec.PlainHTTP = "oci://"+l59Mirror+"/charts/elemental-charts/"+l59CRDChart, "", true
	_, after, asked := l59Run(t, moved.DeepCopy(), c60Registries, true)
	if asked != 0 || after.Spec.Chart != moved.Spec.Chart {
		t.Errorf("moved already: left alone, mirror not asked: %+v asked=%d", after.Spec, asked)
	}

	_, after, _ = l59Run(t, moved.DeepCopy(), "", true)
	if after.Spec.Chart != l59CRDChart || after.Spec.Repo != l59ChartsURL || after.Spec.PlainHTTP || after.Annotations[reconcilers.ChartMirrorAnnotation] != "" {
		t.Errorf("no mirror any more: back to its repository: %+v %v", after.Spec, after.Annotations)
	}
}
