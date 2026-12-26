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

package release_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
)

// c60Mirror starts a registry that holds a release manifest image at beta/uc/rke2/rke2-manifest:1.0 and writes a
// registries file that names it as the mirror of every registry.
func c60Mirror(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("metadata:\n  name: suse-core\n")
	if err := tw.WriteHeader(&tar.Header{Name: "release_manifest.yaml", Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(content)
	_ = tw.Close()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf.Bytes())), nil })
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := name.ParseReference(host + "/beta/uc/rke2/rke2-manifest:1.0")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(t.TempDir(), "registries.yaml")
	if err := os.WriteFile(file, []byte("mirrors:\n  \"*\":\n    endpoint: [\"http://"+host+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(registries.FileEnv, file)
}

// The release manifest is read through the cluster's registry setting: with egress blocked the registry the Release
// names (here a host that does not exist) cannot answer, the mirror does.
func TestTheReleaseManifestIsReadThroughTheMirror(t *testing.T) {
	c60Mirror(t)
	data, err := release.ReadRawCoreManifest(context.Background(), "upstream.invalid/beta/uc/rke2/rke2-manifest:1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "suse-core") {
		t.Errorf("the manifest of the mirror: %q", data)
	}
}

// The pre-flight check that the OS image can be pulled asks the mirror as well.
func TestAnImageIsReachableThroughTheMirror(t *testing.T) {
	c60Mirror(t)
	if err := release.ImageReachable(context.Background(), "oci://upstream.invalid/beta/uc/rke2/rke2-manifest:1.0"); err != nil {
		t.Errorf("reachable through the mirror: %v", err)
	}
	if err := release.ImageReachable(context.Background(), "upstream.invalid/beta/uc/not-there:1.0"); err == nil {
		t.Errorf("an image that no endpoint has is not reachable")
	}
}

// A registries file that cannot be parsed is an error, not a silent read past the mirror.
func TestABrokenRegistriesFileIsAnError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "registries.yaml")
	if err := os.WriteFile(file, []byte("mirrors: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(registries.FileEnv, file)
	if err := release.ImageReachable(context.Background(), "registry.suse.com/x:1"); err == nil || !strings.Contains(err.Error(), "registries file") {
		t.Errorf("the broken file is named: %v", err)
	}
}
