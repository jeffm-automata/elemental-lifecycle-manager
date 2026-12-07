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

package release

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const coreManifest = `schema: v1
metadata:
  name: suse-core
components:
  operatingSystem:
    image:
      base: registry.example.com/os:16.1-79.18
  kubernetes:
    version: v1.37.2+rke2r1
    image: registry.example.com/rke2-tar:1.37.2
`

// testRegistry serves an empty in-memory OCI registry and returns its host.
func testRegistry(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)

	return strings.TrimPrefix(server.URL, "http://")
}

func push(t *testing.T, ref string, files map[string][]byte, mediaType types.MediaType) v1.Image {
	t.Helper()

	img, err := crane.Image(files)
	if err != nil {
		t.Fatal(err)
	}
	img = mutate.MediaType(img, mediaType)

	parsed, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err = remote.Write(parsed, img); err != nil {
		t.Fatal(err)
	}

	return img
}

func TestReadFacts(t *testing.T) {
	host := testRegistry(t)
	repository := host + "/e3p/rke2-manifest"
	ctx := context.Background()

	push(t, repository+":1.37.2-32.1", map[string][]byte{releaseManifestPath: []byte(coreManifest)}, types.OCIManifestSchema1)

	facts, err := ReadFacts(ctx, "oci://"+repository, "1.37.2-32.1")
	if err != nil {
		t.Fatal(err)
	}

	want := Facts{Registry: repository, Version: "1.37.2-32.1", Lineage: "suse-core", KubernetesVersion: "v1.37.2+rke2r1", OSImage: "registry.example.com/os:16.1-79.18"}
	if *facts != want {
		t.Errorf("facts = %+v, want %+v", *facts, want)
	}

	t.Run("a solution release takes its lineage from itself and Kubernetes from its core platform", func(t *testing.T) {
		solution := "schema: v1\nmetadata:\n  name: some-solution\ncorePlatform:\n  image: " + repository + ":1.37.2-32.1\n"
		push(t, host+"/solution-manifest:2.0.0", map[string][]byte{releaseManifestPath: []byte(solution)}, types.OCIManifestSchema1)

		facts, err := ReadFacts(ctx, host+"/solution-manifest", "2.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if facts.Lineage != "some-solution" || facts.KubernetesVersion != "v1.37.2+rke2r1" || facts.Withdrawn {
			t.Errorf("unexpected facts %+v", *facts)
		}
	})

	t.Run("a release that is not in the registry is an error that names it", func(t *testing.T) {
		_, err := ReadFacts(ctx, repository, "9.9.9")
		if err == nil || !strings.Contains(err.Error(), "fetching remote image "+repository+":9.9.9") {
			t.Errorf("unexpected error %v", err)
		}
	})

	t.Run("an image without a release manifest is an error", func(t *testing.T) {
		push(t, host+"/not-a-manifest:1.0.0", map[string][]byte{"other.txt": []byte("x")}, types.OCIManifestSchema1)

		_, err := ReadFacts(ctx, host+"/not-a-manifest", "1.0.0")
		if err == nil || !strings.Contains(err.Error(), "manifest file not found") {
			t.Errorf("unexpected error %v", err)
		}
	})

	t.Run("a registry that does not answer is an error within the deadline of the context", func(t *testing.T) {
		closed := httptest.NewServer(registry.New())
		closedHost := strings.TrimPrefix(closed.URL, "http://")
		closed.Close()

		if _, err := ReadFacts(ctx, closedHost+"/e3p/rke2-manifest", "1.0.0"); err == nil {
			t.Error("expected an error from a registry that is down")
		}
		if err := ImageReachable(ctx, closedHost+"/os:1"); err == nil {
			t.Error("expected an unreachable image on a registry that is down")
		}
	})
}

func TestWithdraw(t *testing.T) {
	for _, mediaType := range []types.MediaType{types.OCIManifestSchema1, types.DockerManifestSchema2} {
		t.Run(string(mediaType), func(t *testing.T) {
			host := testRegistry(t)
			repository := host + "/e3p/rke2-manifest"
			ref := repository + ":1.37.2-30.1-e3p.6"
			ctx := context.Background()

			original := push(t, ref, map[string][]byte{releaseManifestPath: []byte(coreManifest)}, mediaType)
			originalDigest, _ := original.Digest()
			originalLayers, _ := original.Layers()

			const reason = "Defective: after an upgrade RKE2 runs outside its SELinux domain. Use 1.37.2-30.1-e3p.7 or later"

			digest, err := Withdraw(ctx, ref, reason, false)
			if err != nil {
				t.Fatal(err)
			}
			if digest == originalDigest.String() {
				t.Error("the manifest digest did not change with the annotation")
			}

			facts, err := ReadFacts(ctx, repository, "1.37.2-30.1-e3p.6")
			if err != nil {
				t.Fatal(err)
			}
			if !facts.Withdrawn || facts.WithdrawnReason != reason {
				t.Errorf("expected a withdrawn release with its reason, got %+v", *facts)
			}
			if facts.Lineage != "suse-core" || facts.KubernetesVersion != "v1.37.2+rke2r1" {
				t.Errorf("the release manifest is no longer readable after the annotation: %+v", *facts)
			}

			// Nothing but the manifest changes: same layers, same configuration.
			parsed, _ := name.ParseReference(ref)
			pushed, err := remote.Image(parsed)
			if err != nil {
				t.Fatal(err)
			}
			pushedLayers, _ := pushed.Layers()
			if len(pushedLayers) != len(originalLayers) {
				t.Fatalf("layers changed: %d, was %d", len(pushedLayers), len(originalLayers))
			}
			for i := range pushedLayers {
				a, _ := pushedLayers[i].Digest()
				b, _ := originalLayers[i].Digest()
				if a != b {
					t.Errorf("layer %d changed", i)
				}
			}
			pushedConfig, _ := pushed.ConfigName()
			originalConfig, _ := original.ConfigName()
			if pushedConfig != originalConfig {
				t.Error("the image configuration changed")
			}

			if err = ImageReachable(ctx, ref); err != nil {
				t.Errorf("a withdrawn release stays served: %v", err)
			}

			// Offered again: the annotation is taken away and the manifest is the original one.
			digest, err = Withdraw(ctx, ref, "", true)
			if err != nil {
				t.Fatal(err)
			}
			facts, err = ReadFacts(ctx, repository, "1.37.2-30.1-e3p.6")
			if err != nil {
				t.Fatal(err)
			}
			if facts.Withdrawn {
				t.Errorf("expected the release to be offered again, got %+v", *facts)
			}
			_ = digest
		})
	}
}
