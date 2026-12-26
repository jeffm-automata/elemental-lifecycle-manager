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
	"encoding/json"
	"testing"

	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	c60JetstackURL = "https://charts.jetstack.io"
	c60CertManager = "cert-manager"
	c60CertVersion = "v1.20.3"
)

const c60Registries = `
mirrors:
  "*":
    endpoint: ["http://mirror.example:5000"]
configs:
  "mirror.example:5000":
    auth: {username: puller, password: secret}
`

func c60Reconciler(t *testing.T, setting string, inMirror func(string) bool) (*reconcilers.HelmReconciler, client.Client) {
	t.Helper()
	c := testutil.NewFakeClient(testutil.NewTestScheme())
	r := reconcilers.NewStandardHelmReconciler(c, nil)
	r.Registries = func() (*registries.Config, error) { return registries.Parse([]byte(setting)) }
	r.ChartAvailable = func(_ context.Context, ep registries.Endpoint) bool { return inMirror(ep.Ref.Name()) }
	return r, c
}

func c60Jetstack() *upgrade.HelmChartConfig {
	return &upgrade.HelmChartConfig{
		Chart:      &api.HelmChart{Name: "Cert Manager", Chart: c60CertManager, Version: c60CertVersion, Namespace: c60CertManager, Repository: "jetstack"},
		Repository: &api.HelmRepository{Name: "jetstack", URL: c60JetstackURL},
	}
}

func c60Chart() *helmv1.HelmChart {
	return &helmv1.HelmChart{ObjectMeta: metav1.ObjectMeta{Name: c60CertManager, Namespace: reconcilers.HelmChartNamespace},
		Spec: helmv1.HelmChartSpec{Chart: c60CertManager, Repo: c60JetstackURL, Version: c60CertVersion}}
}

// The Helm Controller does not read the nodes' registries.yaml. With a mirror that has the chart, the HelmChart names
// the chart in the mirror (under charts/<repository name> for an HTTP repository), plain HTTP as the file says, and a
// docker config Secret with the mirror's credential.
func TestAChartComesFromTheMirrorOfTheRegistrySetting(t *testing.T) {
	r, c := c60Reconciler(t, c60Registries, func(ref string) bool { return ref == "mirror.example:5000/charts/jetstack/cert-manager:v1.20.3" })
	hc := c60Chart()
	if err := r.ApplyChartSource(context.Background(), c60Jetstack(), hc); err != nil {
		t.Fatal(err)
	}
	if hc.Spec.Chart != "oci://mirror.example:5000/charts/jetstack/cert-manager" || hc.Spec.Repo != "" || hc.Spec.Version != c60CertVersion || !hc.Spec.PlainHTTP {
		t.Fatalf("the chart in the mirror: %+v", hc.Spec)
	}
	if hc.Annotations[reconcilers.ChartMirrorAnnotation] != "mirror.example:5000" {
		t.Errorf("the HelmChart says where the chart comes from: %v", hc.Annotations)
	}
	if hc.Spec.DockerRegistrySecret == nil {
		t.Fatalf("the mirror's credential is handed to the Helm Controller")
	}
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: reconcilers.HelmChartNamespace, Name: hc.Spec.DockerRegistrySecret.Name}, secret); err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Auths map[string]map[string]string `json:"auths"`
	}
	if err := json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &cfg); err != nil {
		t.Fatal(err)
	}
	if secret.Type != corev1.SecretTypeDockerConfigJson || cfg.Auths["mirror.example:5000"]["username"] != "puller" || cfg.Auths["mirror.example:5000"]["password"] != "secret" {
		t.Errorf("docker config of the mirror host: %v %v", secret.Type, cfg)
	}
}

// An OCI repository keeps its path in the mirror, and the mirror's own TLS setting applies.
func TestAnOCIChartKeepsItsPathInTheMirror(t *testing.T) {
	r, _ := c60Reconciler(t, "mirrors:\n  registry.suse.com:\n    endpoint: [\"https://mirror.example\"]\nconfigs:\n  mirror.example:\n    tls: {insecure_skip_verify: true}\n",
		func(string) bool { return true })
	cfg := &upgrade.HelmChartConfig{
		Chart:      &api.HelmChart{Name: "MetalLB", Chart: "metallb", Version: "307.0.3+up0.16.1", Repository: "suse-edge-charts"},
		Repository: &api.HelmRepository{Name: "suse-edge-charts", URL: "oci://registry.suse.com/edge/charts"},
	}
	hc := &helmv1.HelmChart{ObjectMeta: metav1.ObjectMeta{Name: "metallb"}, Spec: helmv1.HelmChartSpec{Chart: "oci://registry.suse.com/edge/charts/metallb"}}
	if err := r.ApplyChartSource(context.Background(), cfg, hc); err != nil {
		t.Fatal(err)
	}
	if hc.Spec.Chart != "oci://mirror.example/edge/charts/metallb" || hc.Spec.PlainHTTP || !hc.Spec.InsecureSkipTLSVerify || hc.Spec.DockerRegistrySecret != nil {
		t.Errorf("the OCI chart in the mirror: %+v", hc.Spec)
	}
}

// A chart that the mirror does not have comes from its repository, as before; what an earlier mirror set is undone.
// Without a setting nothing changes.
func TestAChartNotInTheMirrorComesFromItsRepository(t *testing.T) {
	r, _ := c60Reconciler(t, c60Registries, func(string) bool { return false })
	hc := c60Chart()
	if err := r.ApplyChartSource(context.Background(), c60Jetstack(), hc); err != nil {
		t.Fatal(err)
	}
	if hc.Spec.Chart != c60CertManager || hc.Spec.Repo != c60JetstackURL || hc.Spec.DockerRegistrySecret != nil || hc.Annotations[reconcilers.ChartMirrorAnnotation] != "" {
		t.Errorf("the chart stays at its repository: %+v %v", hc.Spec, hc.Annotations)
	}

	before := c60Chart()
	before.Annotations = map[string]string{reconcilers.ChartMirrorAnnotation: "mirror.example:5000"}
	before.Spec.PlainHTTP, before.Spec.DockerRegistrySecret = true, &corev1.LocalObjectReference{Name: "elemental-registry-mirror-example-5000"}
	if err := r.ApplyChartSource(context.Background(), c60Jetstack(), before); err != nil {
		t.Fatal(err)
	}
	if before.Spec.PlainHTTP || before.Spec.DockerRegistrySecret != nil {
		t.Errorf("what the mirror set is undone: %+v", before.Spec)
	}
	if _, ok := before.Annotations[reconcilers.ChartMirrorAnnotation]; ok {
		t.Errorf("the mirror annotation goes")
	}

	none, _ := c60Reconciler(t, "", func(string) bool { t.Fatal("no mirror, nothing is asked"); return false })
	hc = c60Chart()
	if err := none.ApplyChartSource(context.Background(), c60Jetstack(), hc); err != nil {
		t.Fatal(err)
	}
	if hc.Spec.Repo != c60JetstackURL {
		t.Errorf("without a setting the chart is unchanged: %+v", hc.Spec)
	}
}
