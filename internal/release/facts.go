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
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"go.yaml.in/yaml/v3"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/registries"
)

const releaseManifestPath = "release_manifest.yaml"

// Facts is what can be said about a release from its manifest image alone, without resolving it in full.
// It is what the upgrade path checks compare.
type Facts struct {
	// Registry and Version name the release manifest image.
	Registry string
	Version  string
	// Lineage is the name that the release manifest states (metadata.name), e.g. "suse-core".
	// A cluster stays within one lineage.
	Lineage string
	// KubernetesVersion is the Kubernetes distribution version of the core platform, e.g. "v1.37.2+rke2r1".
	KubernetesVersion string
	// OSImage is the operating system image of the core platform.
	OSImage string
	// Withdrawn is set when the publisher withdrew the release, see lifecyclev1alpha1.WithdrawnAnnotation.
	Withdrawn bool
	// WithdrawnReason is the reason that the publisher gave. May be empty.
	WithdrawnReason string
}

// manifestHeader is the part of a release manifest that Facts is read from.
type manifestHeader struct {
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	CorePlatform struct {
		Image string `yaml:"image"`
	} `yaml:"corePlatform"`
	Components struct {
		OperatingSystem struct {
			Image struct {
				Base string `yaml:"base"`
			} `yaml:"image"`
		} `yaml:"operatingSystem"`
		Kubernetes struct {
			Version string `yaml:"version"`
		} `yaml:"kubernetes"`
	} `yaml:"components"`
}

func remoteOptions(ctx context.Context) []remote.Option {
	return []remote.Option{
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithTransport(http.DefaultTransport),
		remote.WithPlatform(v1.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}),
		remote.WithContext(ctx),
	}
}

// ImageRef returns the reference of the release manifest image of the given release.
func ImageRef(registry, version string) string {
	return fmt.Sprintf("%s:%s", strings.TrimPrefix(registry, "oci://"), version)
}

// ReadFacts reads the release manifest image of the given release and returns what it says about the release.
// Nothing but the manifest image (and, for a solution release, its core platform manifest image) is fetched.
func ReadFacts(ctx context.Context, registry, version string) (*Facts, error) {
	imageRef := ImageRef(registry, version)

	if _, err := name.ParseReference(imageRef); err != nil {
		return nil, fmt.Errorf("parsing image reference %s: %w", imageRef, err)
	}

	// C60: through the cluster's registry setting (mirrors of the nodes' registries.yaml), else from its registry.
	cfg, err := registries.FromEnv()
	if err != nil {
		return nil, err
	}
	var desc *remote.Descriptor
	if _, err = cfg.Try(ctx, imageRef, func(ref name.Reference, opts ...remote.Option) error {
		got, err := remote.Get(ref, opts...)
		if err == nil {
			desc = got
		}
		return err
	}); err != nil {
		return nil, fmt.Errorf("fetching remote image %s: %w", imageRef, err)
	}

	facts := &Facts{Registry: strings.TrimPrefix(registry, "oci://"), Version: version}

	// The publisher may have annotated the image index, the image manifest, or both.
	if desc.MediaType.IsIndex() {
		index, err := desc.ImageIndex()
		if err != nil {
			return nil, fmt.Errorf("reading image index %s: %w", imageRef, err)
		}
		indexManifest, err := index.IndexManifest()
		if err != nil {
			return nil, fmt.Errorf("reading image index %s: %w", imageRef, err)
		}
		facts.noteWithdrawn(indexManifest.Annotations)
	}

	img, err := desc.Image()
	if err != nil {
		return nil, fmt.Errorf("reading image %s: %w", imageRef, err)
	}
	imgManifest, err := img.Manifest()
	if err != nil {
		return nil, fmt.Errorf("reading image manifest %s: %w", imageRef, err)
	}
	facts.noteWithdrawn(imgManifest.Annotations)

	data, err := extractReleaseManifest(img)
	if err != nil {
		return nil, fmt.Errorf("reading release manifest of %s: %w", imageRef, err)
	}

	var top manifestHeader
	if err = yaml.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("parsing release manifest %s: %w", imageRef, err)
	}
	facts.Lineage = top.Metadata.Name

	core := top
	if coreRef := top.CorePlatform.Image; coreRef != "" {
		coreData, err := sourceReader{ctx: ctx}.ReadURI(coreRef)
		if err != nil {
			return nil, fmt.Errorf("reading core platform manifest %s: %w", coreRef, err)
		}
		core = manifestHeader{}
		if err = yaml.Unmarshal(coreData, &core); err != nil {
			return nil, fmt.Errorf("parsing core platform manifest %s: %w", coreRef, err)
		}
	}
	facts.KubernetesVersion = core.Components.Kubernetes.Version
	facts.OSImage = core.Components.OperatingSystem.Image.Base

	return facts, nil
}

func (f *Facts) noteWithdrawn(annotations map[string]string) {
	if reason, ok := annotations[lifecyclev1alpha1.WithdrawnAnnotation]; ok {
		f.Withdrawn = true
		if f.WithdrawnReason == "" {
			f.WithdrawnReason = strings.TrimSpace(reason)
		}
	}
}

// extractReleaseManifest returns the contents of the release manifest file of the given image.
func extractReleaseManifest(img v1.Image) ([]byte, error) {
	imageReadCloser := mutate.Extract(img)
	defer func() {
		_ = imageReadCloser.Close()
	}()

	tarReader := tar.NewReader(imageReadCloser)
	for {
		header, err := tarReader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("manifest file not found in image at path: %s", releaseManifestPath)
			}
			return nil, fmt.Errorf("reading tar stream: %w", err)
		}

		if header.Name == releaseManifestPath {
			manifestData, err := io.ReadAll(tarReader)
			if err != nil {
				return nil, fmt.Errorf("reading manifest file contents: %w", err)
			}
			return manifestData, nil
		}
	}
}

// ImageReachable reports whether the manifest of the given image can be read from its registry, without
// pulling the image. A nil error means that it can.
//
// C60: the image is looked for through the cluster's registry setting (the mirrors of the nodes' registries.yaml)
// first, as the nodes' container runtime pulls it.
func ImageReachable(ctx context.Context, imageRef string) error {
	if _, err := name.ParseReference(strings.TrimPrefix(imageRef, "oci://")); err != nil {
		return fmt.Errorf("parsing image reference %s: %w", imageRef, err)
	}

	cfg, err := registries.FromEnv()
	if err != nil {
		return err
	}
	if _, err = cfg.Try(ctx, imageRef, func(ref name.Reference, opts ...remote.Option) error {
		if _, err := remote.Head(ref, opts...); err != nil {
			// Some registries do not answer HEAD requests for manifests.
			_, getErr := remote.Get(ref, opts...)
			return getErr
		}
		return nil
	}); err != nil {
		return fmt.Errorf("reading %s: %w", imageRef, err)
	}

	return nil
}

// LineageOf returns the lineage of a resolved manifest the way ReadFacts returns it for the manifest image:
// the name of the solution manifest when the release is a solution, else the name of the core manifest.
func LineageOf(solutionName, coreName string) string {
	if solutionName != "" {
		return solutionName
	}
	return coreName
}

// Withdraw sets (or, with remove, deletes) the withdrawn annotation on the manifest of the given release manifest
// image and pushes it under the same tag. Layers and configuration are not changed; the digest of the manifest is.
// It is what a publisher runs, not the Lifecycle Manager: see hack/withdraw.
func Withdraw(ctx context.Context, imageRef, reason string, remove bool) (string, error) {
	ref, err := name.ParseReference(strings.TrimPrefix(imageRef, "oci://"))
	if err != nil {
		return "", fmt.Errorf("parsing image reference %s: %w", imageRef, err)
	}

	desc, err := remote.Get(ref, remoteOptions(ctx)...)
	if err != nil {
		return "", fmt.Errorf("fetching remote image %s: %w", imageRef, err)
	}
	if desc.MediaType.IsIndex() {
		return "", fmt.Errorf("%s is an image index: annotate the image of each platform, or the index, with a registry tool", imageRef)
	}

	img, err := desc.Image()
	if err != nil {
		return "", fmt.Errorf("reading image %s: %w", imageRef, err)
	}

	manifest, err := img.Manifest()
	if err != nil {
		return "", fmt.Errorf("reading image manifest %s: %w", imageRef, err)
	}

	annotations := map[string]string{}
	for k, v := range manifest.Annotations {
		annotations[k] = v
	}
	if remove {
		delete(annotations, lifecyclev1alpha1.WithdrawnAnnotation)
	} else {
		annotations[lifecyclev1alpha1.WithdrawnAnnotation] = reason
	}

	annotated := &annotatedImage{Image: img, annotations: annotations}
	if err = remote.Write(ref, annotated, remoteOptions(ctx)...); err != nil {
		return "", fmt.Errorf("pushing %s: %w", imageRef, err)
	}

	digest, err := annotated.Digest()
	if err != nil {
		return "", err
	}

	return digest.String(), nil
}

// annotatedImage is an image with the annotations of its manifest replaced. Unlike mutate.Annotations it can
// also take an annotation away.
type annotatedImage struct {
	v1.Image
	annotations map[string]string
}

func (a *annotatedImage) Manifest() (*v1.Manifest, error) {
	manifest, err := a.Image.Manifest()
	if err != nil {
		return nil, err
	}

	annotated := manifest.DeepCopy()
	annotated.Annotations = nil
	if len(a.annotations) > 0 {
		annotated.Annotations = a.annotations
	}

	return annotated, nil
}

func (a *annotatedImage) RawManifest() ([]byte, error) {
	manifest, err := a.Manifest()
	if err != nil {
		return nil, err
	}

	return json.Marshal(manifest)
}

func (a *annotatedImage) Digest() (v1.Hash, error) {
	return partial.Digest(a)
}

func (a *annotatedImage) Size() (int64, error) {
	return partial.Size(a)
}
