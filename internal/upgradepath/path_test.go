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

package upgradepath

import (
	"strings"
	"testing"

	"github.com/suse/elemental-lifecycle-manager/internal/release"
)

func nodes(versions ...string) []Node {
	out := make([]Node, 0, len(versions))
	for i, v := range versions {
		out = append(out, Node{Name: "node" + string(rune('1'+i)), KubeletVersion: v})
	}
	return out
}

func TestCheck(t *testing.T) {
	const (
		rke2137_1 = "v1.37.1+rke2r1"
		rke2137_2 = "v1.37.2+rke2r1"
	)

	applied := Current{ReleaseVersion: "1.37.2-30.1", Lineage: "suse-core", Registry: "registry.example.com/rke2-manifest", Nodes: nodes(rke2137_2, rke2137_2)}
	firstRelease := Current{Nodes: nodes(rke2137_1, rke2137_1, rke2137_1)}

	tests := []struct {
		name    string
		current Current
		target  release.Facts
		reasons []Reason
		says    []string
	}{
		{
			name:    "a newer release of the same line is a valid upgrade",
			current: applied,
			target:  release.Facts{Version: "1.37.2-32.1", Lineage: "suse-core", KubernetesVersion: rke2137_2},
		},
		{
			name:    "the next Kubernetes minor version is a valid upgrade",
			current: applied,
			target:  release.Facts{Version: "1.38.0-1.1", Lineage: "suse-core", KubernetesVersion: "v1.38.0+rke2r1"},
		},
		{
			name:    "a lower release version is a downgrade",
			current: applied,
			target:  release.Facts{Version: "1.37.2-20.3", Lineage: "suse-core", KubernetesVersion: rke2137_2},
			reasons: []Reason{ReasonDowngrade},
			says:    []string{"downgrade refused", "1.37.2-20.3", "applied release 1.37.2-30.1"},
		},
		{
			name:    "first Release: an older Kubernetes than a node runs is a downgrade",
			current: Current{Nodes: nodes(rke2137_2, rke2137_1)},
			target:  release.Facts{Version: "1.37.1-17.1", KubernetesVersion: rke2137_1},
			reasons: []Reason{ReasonDowngrade},
			says:    []string{"downgrade refused", "node node1 runs the newer v1.37.2+rke2r1"},
		},
		{
			name:    "first Release: the Kubernetes version that the nodes run is no downgrade",
			current: firstRelease,
			target:  release.Facts{Version: "1.37.1-18.1", KubernetesVersion: rke2137_1},
		},
		{
			name:    "another lineage is another line",
			current: applied,
			target:  release.Facts{Version: "1.37.2-32.1", Lineage: "some-solution", KubernetesVersion: rke2137_2},
			reasons: []Reason{ReasonOtherLine},
			says:    []string{"another line of releases (some-solution)", "line suse-core"},
		},
		{
			name:    "unknown lineage of the applied release: another repository is another line",
			current: Current{ReleaseVersion: "1.37.2-30.1", Registry: "registry.example.com/rke2-manifest", Nodes: nodes(rke2137_2)},
			target:  release.Facts{Version: "1.37.2-32.1", Registry: "oci://registry.example.com/other/k3s-manifest", Lineage: "suse-core", KubernetesVersion: rke2137_2},
			reasons: []Reason{ReasonOtherLine},
			says:    []string{"repository k3s-manifest", "from rke2-manifest"},
		},
		{
			name:    "unknown lineage of the applied release: the same repository name on another registry is the same line",
			current: Current{ReleaseVersion: "1.37.2-30.1", Registry: "registry.example.com/rke2-manifest", Nodes: nodes(rke2137_2)},
			target:  release.Facts{Version: "1.37.2-32.1", Registry: "mirror.example.com:5000/e3p/rke2-manifest/", Lineage: "suse-core", KubernetesVersion: rke2137_2},
		},
		{
			name:    "first Release: another Kubernetes distribution than the nodes run is another line",
			current: firstRelease,
			target:  release.Facts{Version: "1.37.2-1.1", Lineage: "suse-core-k3s", KubernetesVersion: "v1.37.2+k3s1"},
			reasons: []Reason{ReasonOtherLine},
			says:    []string{"Kubernetes distribution k3s", "runs rke2"},
		},
		{
			name:    "a withdrawn release is refused with the reason of its publisher",
			current: applied,
			target:  release.Facts{Version: "1.37.2-32.1", Lineage: "suse-core", KubernetesVersion: rke2137_2, Withdrawn: true, WithdrawnReason: "Defective: RKE2 runs outside its SELinux domain"},
			reasons: []Reason{ReasonWithdrawn},
			says:    []string{"release 1.37.2-32.1 is withdrawn by its publisher", "Defective: RKE2 runs outside its SELinux domain"},
		},
		{
			name:    "first Release: a withdrawn release is refused, also without a reason",
			current: firstRelease,
			target:  release.Facts{Version: "1.37.2-32.1", KubernetesVersion: rke2137_2, Withdrawn: true},
			reasons: []Reason{ReasonWithdrawn},
			says:    []string{"is withdrawn by its publisher and can not be applied"},
		},
		{
			name:    "two Kubernetes minor versions ahead skips one",
			current: applied,
			target:  release.Facts{Version: "1.39.0-1.1", Lineage: "suse-core", KubernetesVersion: "v1.39.0+rke2r1"},
			reasons: []Reason{ReasonSkippedMinor},
			says:    []string{"may not skip a Kubernetes minor version", "Kubernetes 1.38 first"},
		},
		{
			name:    "first Release: the lowest node decides whether a minor version is skipped",
			current: Current{Nodes: nodes("v1.36.5+rke2r1", rke2137_1)},
			target:  release.Facts{Version: "1.38.0-1.1", KubernetesVersion: "v1.38.0+rke2r1"},
			reasons: []Reason{ReasonSkippedMinor},
			says:    []string{"node node1 runs v1.36.5+rke2r1", "Kubernetes 1.37 first"},
		},
		{
			name:    "every reason is reported, not only the first",
			current: applied,
			target:  release.Facts{Version: "1.35.0-1.1", Lineage: "other", KubernetesVersion: "v1.35.0+k3s1", Withdrawn: true, WithdrawnReason: "broken"},
			reasons: []Reason{ReasonWithdrawn, ReasonDowngrade, ReasonOtherLine},
		},
		{
			name:    "a cluster without readable node versions is judged by its release alone",
			current: Current{ReleaseVersion: "1.37.2-30.1", Lineage: "suse-core", Nodes: nodes("", "garbage")},
			target:  release.Facts{Version: "1.39.0-1.1", Lineage: "suse-core", KubernetesVersion: "v1.39.0+rke2r1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refusals := Check(tt.current, tt.target)

			if len(refusals) != len(tt.reasons) {
				t.Fatalf("expected reasons %v, got %v", tt.reasons, refusals)
			}
			for _, reason := range tt.reasons {
				if !refusals.Has(reason) {
					t.Errorf("expected reason %s in %v", reason, refusals)
				}
			}
			for _, text := range tt.says {
				if !strings.Contains(refusals.Error(), text) {
					t.Errorf("expected %q in the refusal %q", text, refusals.Error())
				}
			}
		})
	}
}

func TestDistribution(t *testing.T) {
	for version, want := range map[string]string{
		"v1.37.2+rke2r1": "rke2",
		"v1.37.2+k3s1":   "k3s",
		"1.37.2+RKE2r12": "rke2",
		"v1.37.2":        "",
		"":               "",
		"v1.37.2+gke.1":  "gke",
	} {
		if got := Distribution(version); got != want {
			t.Errorf("Distribution(%q) = %q, want %q", version, got, want)
		}
	}
}
