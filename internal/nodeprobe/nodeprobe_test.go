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
