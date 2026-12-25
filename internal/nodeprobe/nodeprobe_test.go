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

package nodeprobe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func host(t *testing.T, deployment, marker string) string {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "etc", "elemental")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"deployment.yaml": deployment, "release.yaml": marker} {
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const (
	freshDeployment    = "sourceOS:\n  uri: raw:///run/initramfs/live/LiveOS/squashfs.img\ndisks:\n- device: /dev/vda\n"
	upgradedDeployment = "sourceOS:\n  uri: oci://192.168.123.232:5000/e3p/base-os-kernel-default:16.1-79.18-e3p.1\ndisks: []\n"
	marker             = "release: 1.37.2-32.1-e3p.2\nosImage: 192.168.123.232:5000/e3p/base-os-kernel-default:16.1-79.18-e3p.1\n"
)

func TestRead(t *testing.T) {
	const image = "192.168.123.232:5000/e3p/base-os-kernel-default:16.1-79.18-e3p.1"

	t.Run("a node created from a node image answers with its release marker", func(t *testing.T) {
		if got := Read(host(t, freshDeployment, marker)); got != (Result{OSImage: image, Source: "marker"}) {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("an upgraded node answers with the image it was deployed from, whatever the marker of its installation says", func(t *testing.T) {
		old := "osImage: 192.168.123.232:5000/e3p/base-os-kernel-default:16.1-70.1\n"
		if got := Read(host(t, upgradedDeployment, old)); got != (Result{OSImage: image, Source: "deployment"}) {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("a fresh node without a marker does not say, and is therefore upgraded as before", func(t *testing.T) {
		got := Read(host(t, freshDeployment, ""))
		if got.OSImage != "" || !strings.Contains(got.Error, "release.yaml can not be read") {
			t.Errorf("got %+v", got)
		}
		if got = Read(host(t, freshDeployment, "release: x\n")); got.OSImage != "" || !strings.Contains(got.Error, "names no operating system image") {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("a host that is not an Elemental system says so", func(t *testing.T) {
		if got := Read(t.TempDir()); got.OSImage != "" || !strings.Contains(got.Error, "deployment.yaml") {
			t.Errorf("got %+v", got)
		}
	})
}

func TestParseAndSameImage(t *testing.T) {
	result, ok := Parse(`{"osImage":"reg/os:1","source":"marker"}`)
	if !ok || result.OSImage != "reg/os:1" || result.Source != "marker" {
		t.Errorf("got %+v %v", result, ok)
	}
	for _, bad := range []string{"", "  ", "not json"} {
		if _, ok := Parse(bad); ok {
			t.Errorf("%q is not an answer", bad)
		}
	}

	if !SameImage("oci://reg/os:1", "reg/os:1") || SameImage("reg/os:1", "reg/os:2") || SameImage("", "") {
		t.Error("SameImage compares references without their scheme and never matches an empty one")
	}
}

// C54: the release a node was installed from, for the check of the first Release of a cluster.
func TestReleaseManifest(t *testing.T) {
	const (
		image  = "registry.example.com:5000/e3p/base-os-kernel-default:16.1-79.18-e3p.1"
		marked = "releaseManifest: oci://registry.example.com/beta/uc/rke2/rke2-manifest:1.37.1-17.1\n" +
			"osImage: " + image + "\n"
	)

	t.Run("a fresh node names the release manifest of its marker, and where it was installed from", func(t *testing.T) {
		got := Read(host(t, freshDeployment, marked))
		want := Result{OSImage: image, Source: "marker", ReleaseManifest: "registry.example.com/beta/uc/rke2/rke2-manifest:1.37.1-17.1"}
		if got != want {
			t.Fatalf("got %+v", got)
		}
		repo, version, ok := got.InstalledFrom()
		if !ok || repo != "registry.example.com/beta/uc/rke2/rke2-manifest" || version != "1.37.1-17.1" {
			t.Errorf("InstalledFrom: %q %q %v", repo, version, ok)
		}
	})

	t.Run("an upgraded node reports the marker's manifest, but does not say it was installed from it", func(t *testing.T) {
		got := Read(host(t, upgradedDeployment, marked))
		if got.Source != "deployment" || got.ReleaseManifest == "" {
			t.Fatalf("got %+v", got)
		}
		if _, _, ok := got.InstalledFrom(); ok {
			t.Error("a node that was upgraded does not run its installation any more")
		}
	})

	t.Run("a marker without a manifest, an error and references without a tag tell nothing", func(t *testing.T) {
		if got := Read(host(t, freshDeployment, marker)); got.ReleaseManifest != "" {
			t.Errorf("got %+v", got)
		}
		for _, r := range []Result{
			{Source: "marker", ReleaseManifest: "reg:5000/rke2-manifest"},
			{Source: "marker", ReleaseManifest: "reg/rke2-manifest:"},
			{Source: "marker", ReleaseManifest: "reg/rke2-manifest:1.0", Error: "x"},
			{Source: "marker"},
		} {
			if _, _, ok := r.InstalledFrom(); ok {
				t.Errorf("%+v must not tell", r)
			}
		}
		repo, version, ok := Result{Source: "marker", ReleaseManifest: "reg:5000/e3p/rke2-manifest:1.37.2-42.1-e3p.5@sha256:abc"}.InstalledFrom()
		if !ok || repo != "reg:5000/e3p/rke2-manifest" || version != "1.37.2-42.1-e3p.5" {
			t.Errorf("a registry port and a digest: %q %q %v", repo, version, ok)
		}
	})

	t.Run("the answer keeps the manifest through Parse", func(t *testing.T) {
		got, ok := Parse(`{"osImage":"reg/os:1","source":"marker","releaseManifest":"reg/rke2-manifest:1.0"}`)
		if !ok || got.ReleaseManifest != "reg/rke2-manifest:1.0" {
			t.Errorf("got %+v %v", got, ok)
		}
	})
}

// C58: a node upgraded by a tool that records the release it installs still tells which release it runs (L51 defect L1).
func TestReleaseOfAnUpgradedNode(t *testing.T) {
	const (
		image    = "192.168.123.232:5000/e3p/base-os-kernel-default:16.1-79.18-e3p.1"
		upgraded = "# self-generated content, do not edit\n\nreleaseManifest: oci://192.168.123.232:5000/e3p/rke2-manifest:1.37.2-42.1-e3p.8\n" +
			"osImage: " + image + "\n"
	)

	t.Run("the marker that the upgrade wrote names the image of the deployment: it tells the release", func(t *testing.T) {
		got := Read(host(t, upgradedDeployment, upgraded))
		want := Result{OSImage: image, Source: "deployment", ReleaseManifest: "192.168.123.232:5000/e3p/rke2-manifest:1.37.2-42.1-e3p.8", MarkerCurrent: true}
		if got != want {
			t.Fatalf("got %+v", got)
		}
		repo, version, ok := got.InstalledFrom()
		if !ok || repo != "192.168.123.232:5000/e3p/rke2-manifest" || version != "1.37.2-42.1-e3p.8" {
			t.Errorf("InstalledFrom: %q %q %v", repo, version, ok)
		}
	})

	t.Run("a marker of another image describes an earlier snapshot and tells nothing", func(t *testing.T) {
		stale := strings.Replace(upgraded, "16.1-79.18-e3p.1", "16.1-79.18-e3p.0", 1)
		got := Read(host(t, upgradedDeployment, stale))
		if got.MarkerCurrent {
			t.Fatalf("got %+v", got)
		}
		if _, _, ok := got.InstalledFrom(); ok {
			t.Error("a stale marker must not tell")
		}
	})

	t.Run("an upgraded node without a marker (an older tool) does not say, as before", func(t *testing.T) {
		got := Read(host(t, upgradedDeployment, ""))
		if got != (Result{OSImage: image, Source: "deployment"}) {
			t.Fatalf("got %+v", got)
		}
		if _, _, ok := got.InstalledFrom(); ok {
			t.Error("no marker, no release")
		}
	})

	t.Run("the answer keeps the flag through Parse", func(t *testing.T) {
		got, ok := Parse(`{"osImage":"reg/os:1","source":"deployment","releaseManifest":"reg/rke2-manifest:1.0","markerCurrent":true}`)
		if !ok || !got.MarkerCurrent {
			t.Fatalf("got %+v %v", got, ok)
		}
		if _, version, ok := got.InstalledFrom(); !ok || version != "1.0" {
			t.Errorf("InstalledFrom: %q %v", version, ok)
		}
	})
}
