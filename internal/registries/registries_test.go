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

package registries_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/suse/elemental-lifecycle-manager/internal/registries"
)

func parse(t *testing.T, data string) *registries.Config {
	t.Helper()
	c, err := registries.Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func refs(t *testing.T, c *registries.Config, reference string) []string {
	t.Helper()
	eps, err := c.Endpoints(reference)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(eps))
	for _, e := range eps {
		out = append(out, e.Ref.Name())
	}
	return out
}

// One mirror for every registry (the create form of the extension writes "*"): every reference is asked at the
// mirror first, with its repository path, then at its own registry (containerd falls back to the default endpoint).
func TestTheWildcardMirrorComesFirstThenTheRegistryItself(t *testing.T) {
	c := parse(t, `
mirrors:
  "*":
    endpoint: ["http://mirror.example:5000"]
configs:
  "mirror.example:5000":
    auth: {username: puller, password: secret}
`)
	got := refs(t, c, "oci://registry.suse.com/beta/uc/rke2/rke2-manifest:1.37.2-42.1")
	want := []string{"mirror.example:5000/beta/uc/rke2/rke2-manifest:1.37.2-42.1", "registry.suse.com/beta/uc/rke2/rke2-manifest:1.37.2-42.1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("endpoints %v, want %v", got, want)
	}
	eps, _ := c.Endpoints("registry.suse.com/beta/uc/rke2/rke2-manifest:1.37.2-42.1")
	if !eps[0].Mirror || !eps[0].PlainHTTP || eps[0].Auth == nil || eps[0].Auth.Username != "puller" {
		t.Errorf("the mirror speaks plain HTTP and has the configured credential: %+v", eps[0])
	}
	if eps[1].Mirror || eps[1].Auth != nil {
		t.Errorf("the registry itself has no credential of the mirror: %+v", eps[1])
	}
}

func TestAMirrorOfTheRegistryWinsOverTheWildcardAndRewritesApply(t *testing.T) {
	c := parse(t, `
mirrors:
  "*":
    endpoint: ["https://all.example"]
  registry.suse.com:
    endpoint: ["https://suse-mirror.example", "https://second.example:8443"]
    rewrite:
      "^beta/uc/(.*)": "suse/$1"
`)
	got := refs(t, c, "registry.suse.com/beta/uc/base-os:16.1")
	want := []string{"suse-mirror.example/suse/base-os:16.1", "second.example:8443/suse/base-os:16.1", "registry.suse.com/beta/uc/base-os:16.1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("endpoints %v, want %v", got, want)
	}
	if got := refs(t, c, "docker.io/rancher/rke2-upgrade:v1.37.2-rke2r1"); got[0] != "all.example/rancher/rke2-upgrade:v1.37.2-rke2r1" {
		t.Errorf("another registry takes the wildcard: %v", got)
	}
}

func TestDigestsStayAndEndpointsWithAPathAreSkipped(t *testing.T) {
	c := parse(t, `
mirrors:
  "*":
    endpoint: ["https://prefixed.example/some/path", "mirror.example"]
`)
	digest := "sha256:" + strings.Repeat("a", 64)
	got := refs(t, c, "registry.suse.com/x/y@"+digest)
	want := []string{"mirror.example/x/y@" + digest, "registry.suse.com/x/y@" + digest}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("endpoints %v, want %v", got, want)
	}
}

func TestNoSettingIsTheReferenceAlone(t *testing.T) {
	var none *registries.Config
	if got := refs(t, none, "registry.suse.com/x/y:1"); len(got) != 1 || got[0] != "registry.suse.com/x/y:1" {
		t.Errorf("without a setting only the registry itself: %v", got)
	}
	c, err := registries.Load(t.TempDir() + "/missing.yaml")
	if err != nil || c != nil {
		t.Errorf("a missing file is no setting: %v %v", c, err)
	}
	if _, err := registries.Parse([]byte("mirrors: [")); err == nil {
		t.Errorf("a file that is not YAML is an error")
	}
}

func TestAuthAsUserPasswordInBase64(t *testing.T) {
	c := parse(t, `
mirrors:
  "*":
    endpoint: ["https://mirror.example"]
configs:
  mirror.example:
    auth: {auth: "cHVsbGVyOnNlY3JldA=="}
    tls: {insecure_skip_verify: true}
`)
	eps, _ := c.Endpoints("quay.io/jetstack/cert-manager-controller:v1.20.3")
	a, err := eps[0].Authenticator()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := a.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Username != "puller" || cfg.Password != "secret" || !eps[0].InsecureSkipVerify {
		t.Errorf("credential and TLS setting of the mirror host: %+v %+v", cfg, eps[0])
	}
}

func TestChartMirrorsForOCIAndHTTPRepositories(t *testing.T) {
	c := parse(t, `
mirrors:
  "*":
    endpoint: ["http://mirror.example:5000"]
`)
	oci, _ := url.Parse("oci://registry.suse.com/edge/charts")
	got := c.ChartMirrors(oci, "suse-edge-charts", "metallb", "307.0.3+up0.16.1")
	if len(got) != 1 || got[0].Ref.Name() != "mirror.example:5000/edge/charts/metallb:307.0.3_up0.16.1" {
		t.Fatalf("an OCI chart keeps its path in the mirror, '+' written as '_': %v", got)
	}
	if registries.OCIChart(got[0]) != "oci://mirror.example:5000/edge/charts/metallb" {
		t.Errorf("spec.chart of the HelmChart: %s", registries.OCIChart(got[0]))
	}
	web, _ := url.Parse("https://charts.jetstack.io")
	got = c.ChartMirrors(web, "jetstack", "cert-manager", "v1.20.3")
	if len(got) != 1 || got[0].Ref.Name() != "mirror.example:5000/charts/jetstack/cert-manager:v1.20.3" {
		t.Fatalf("a chart of an HTTP repository is under charts/<repository name>: %v", got)
	}
	if got := (&registries.Config{}).ChartMirrors(web, "jetstack", "cert-manager", "v1.20.3"); got != nil {
		t.Errorf("no mirror, no chart mirror: %v", got)
	}
}

// Try asks the mirror first and stops at the first endpoint that has the image; an endpoint without it is passed.
func TestTryReadsThroughTheMirror(t *testing.T) {
	mirror := httptest.NewServer(registry.New())
	defer mirror.Close()
	host := strings.TrimPrefix(mirror.URL, "http://")

	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	dst, _ := name.ParseReference(host + "/beta/uc/rke2/rke2-manifest:1.0")
	if err := remote.Write(dst, img); err != nil {
		t.Fatal(err)
	}

	c := parse(t, "mirrors:\n  \"*\":\n    endpoint: [\"http://"+host+"\"]\n")
	ep, err := c.Try(context.Background(), "oci://upstream.invalid/beta/uc/rke2/rke2-manifest:1.0", func(ref name.Reference, opts ...remote.Option) error {
		_, err := remote.Get(ref, opts...)
		return err
	})
	if err != nil || !ep.Mirror {
		t.Fatalf("read at the mirror: %+v %v", ep, err)
	}

	_, err = c.Try(context.Background(), "oci://upstream.invalid/not/there:1.0", func(ref name.Reference, opts ...remote.Option) error {
		_, err := remote.Get(ref, opts...)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "mirror "+host+"/not/there:1.0") || !strings.Contains(err.Error(), "upstream.invalid/not/there:1.0") {
		t.Errorf("the error names every endpoint tried: %v", err)
	}
}

// The init container of the chart hands the nodes' file (root's, 0600) to the Lifecycle Manager's user.
func TestCopyHandsTheNodesFileOver(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "registries.yaml"), filepath.Join(dir, "out", "registries.yaml")
	if err := os.Mkdir(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := registries.Copy(src, dst, os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("no file on the node is no setting: %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("nothing is written for a node without the file")
	}
	content := "mirrors:\n  \"*\":\n    endpoint: [\"https://mirror.example\"]\n"
	if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := registries.Copy(src, dst, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	info, _ := os.Stat(dst)
	if err != nil || string(got) != content || info.Mode().Perm() != 0o400 {
		t.Errorf("copied with mode 0400: %q %v %v", got, info.Mode(), err)
	}
	if err := os.WriteFile(src, []byte("mirrors: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := registries.Copy(src, dst, os.Getuid(), os.Getgid()); err == nil {
		t.Errorf("a file that does not parse is not handed over")
	}
}
