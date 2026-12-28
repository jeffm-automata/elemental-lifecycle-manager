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

package v1alpha1

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// testFactsReader is what the webhook of the test suite learns about a release: nothing. The registry of the
// suite does not exist, and the requests of the suite are then accepted with a warning, as they are when a real
// registry does not answer.
func testFactsReader(_ context.Context, registry, version string) (*release.Facts, error) {
	return nil, fmt.Errorf("fetching remote image %s:%s: no such host", registry, version)
}

const pathRegistry = "registry.example.com/e3p/rke2-manifest"

// knownReleases is the registry of these tests.
var knownReleases = map[string]release.Facts{
	"1.37.1-17.1":        {Lineage: "suse-core", KubernetesVersion: "v1.37.1+rke2r1"},
	"1.37.2-30.1-e3p.6":  {Lineage: "suse-core", KubernetesVersion: "v1.37.2+rke2r1", Withdrawn: true, WithdrawnReason: "Defective: after an upgrade RKE2 runs outside its SELinux domain. Use 1.37.2-30.1-e3p.7 or later"},
	"1.37.2-30.1-e3p.10": {Lineage: "suse-core", KubernetesVersion: "v1.37.2+rke2r1"},
	"1.37.2-32.1-e3p.1":  {Lineage: "suse-core", KubernetesVersion: "v1.37.2+rke2r1"},
	"1.37.2-33.1":        {Lineage: "suse-core-k3s", KubernetesVersion: "v1.37.2+k3s1"},
	"1.37.2-34.1":        {Lineage: "some-solution", KubernetesVersion: "v1.37.2+rke2r1"},
	"1.39.0-1.1":         {Lineage: "suse-core", KubernetesVersion: "v1.39.0+rke2r1"},
	"1.36.6-9.1":         {Lineage: "suse-core", KubernetesVersion: "v1.36.6+rke2r1"},
}

func pathFacts(_ context.Context, registry, version string) (*release.Facts, error) {
	facts, ok := knownReleases[version]
	if !ok {
		return nil, fmt.Errorf("fetching remote image %s:%s: MANIFEST_UNKNOWN", registry, version)
	}
	facts.Registry, facts.Version = registry, version
	return &facts, nil
}

func pathNode(name, kubelet string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubelet}}}
}

func pathRelease(version, applied string) *lifecyclev1alpha1.Release {
	rel := &lifecyclev1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: "elemental-system"},
		Spec:       lifecyclev1alpha1.ReleaseSpec{Version: version, Registry: pathRegistry},
	}
	if applied != "" {
		rel.Status.Version = applied
		rel.Status.Conditions = []metav1.Condition{{Type: lifecyclev1alpha1.ConditionApplied, Status: metav1.ConditionTrue, Reason: lifecyclev1alpha1.UpgradeSucceeded}}
	}
	return rel
}

func validator(objects ...client.Object) *ReleaseValidator {
	return &ReleaseValidator{client: testutil.NewFakeClient(testutil.NewTestScheme(), objects...), readFacts: pathFacts}
}

func expectRefused(t *testing.T, err error, says ...string) {
	t.Helper()

	if err == nil {
		t.Fatal("expected the request to be refused")
	}
	for _, text := range says {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("expected %q in the refusal %q", text, err.Error())
		}
	}
}

// The first Release of a cluster: no Release was applied, what the cluster runs is known from its nodes.
func TestFirstReleaseIsCheckedAgainstTheNodes(t *testing.T) {
	ctx := context.Background()
	on137_2 := []client.Object{pathNode("cp1", "v1.37.2+rke2r1"), pathNode("worker1", "v1.37.2+rke2r1")}

	t.Run("a valid target is accepted without a warning", func(t *testing.T) {
		warnings, err := validator(on137_2...).ValidateCreate(ctx, pathRelease("1.37.2-32.1-e3p.1", ""))
		if err != nil || len(warnings) != 0 {
			t.Fatalf("unexpected answer: %v, warnings %v", err, warnings)
		}
	})

	t.Run("a downgrade is refused", func(t *testing.T) {
		_, err := validator(on137_2...).ValidateCreate(ctx, pathRelease("1.37.1-17.1", ""))
		expectRefused(t, err, "release 1.37.1-17.1 is not a valid upgrade for this cluster", "downgrade refused",
			"carries Kubernetes v1.37.1+rke2r1", "runs the newer v1.37.2+rke2r1")
	})

	t.Run("a release of another line is refused", func(t *testing.T) {
		_, err := validator(on137_2...).ValidateCreate(ctx, pathRelease("1.37.2-33.1", ""))
		expectRefused(t, err, "belongs to another line of releases", "Kubernetes distribution k3s", "runs rke2")
	})

	t.Run("a withdrawn release is refused with the reason of its publisher", func(t *testing.T) {
		_, err := validator(on137_2...).ValidateCreate(ctx, pathRelease("1.37.2-30.1-e3p.6", ""))
		expectRefused(t, err, "release 1.37.2-30.1-e3p.6 is withdrawn by its publisher and can not be applied",
			"RKE2 runs outside its SELinux domain. Use 1.37.2-30.1-e3p.7 or later")
	})

	t.Run("a skipped Kubernetes minor version is refused", func(t *testing.T) {
		_, err := validator(on137_2...).ValidateCreate(ctx, pathRelease("1.39.0-1.1", ""))
		expectRefused(t, err, "may not skip a Kubernetes minor version", "upgrade to a release with Kubernetes 1.38 first")
	})

	t.Run("a target whose registry does not answer is accepted with a warning that names the pre-flight", func(t *testing.T) {
		v := validator(on137_2...)
		v.readFacts = func(context.Context, string, string) (*release.Facts, error) {
			return nil, errors.New("dial tcp: i/o timeout")
		}

		warnings, err := v.ValidateCreate(ctx, pathRelease("1.37.2-32.1-e3p.1", ""))
		if err != nil {
			t.Fatalf("a registry that does not answer must not fail the admission: %v", err)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "could not be checked now") || !strings.Contains(warnings[0], "status.preflight") {
			t.Errorf("unexpected warnings %v", warnings)
		}
	})
}

// An applied Release is edited to another version.
func TestUpdateIsCheckedAgainstTheAppliedReleaseAndTheNodes(t *testing.T) {
	ctx := context.Background()
	const applied = "1.37.2-30.1-e3p.10"

	// The controller cached the manifest of the applied release when it applied it: that is where its lineage is known from.
	cache := &release.ManifestCache{}
	objects := func() []client.Object {
		c := testutil.NewFakeClient(testutil.NewTestScheme())
		cache.Client = c
		manifest := &resolver.ResolvedManifest{CorePlatform: &core.ReleaseManifest{Metadata: &core.Metadata{}}}
		manifest.CorePlatform.Metadata.Name = "suse-core"
		if err := cache.Set(ctx, "elemental-system", applied, manifest); err != nil {
			t.Fatal(err)
		}
		configMaps := &corev1.ConfigMapList{}
		if err := c.List(ctx, configMaps); err != nil || len(configMaps.Items) != 1 {
			t.Fatalf("manifest cache not written: %v", err)
		}
		cm := configMaps.Items[0]
		cm.ResourceVersion = ""
		return []client.Object{&cm, pathNode("cp1", "v1.37.2+rke2r1"), pathNode("worker1", "v1.37.2+rke2r1")}
	}

	update := func(target string) error {
		_, err := validator(objects()...).ValidateUpdate(ctx, pathRelease(applied, applied), pathRelease(target, applied))
		return err
	}

	if err := update("1.37.2-32.1-e3p.1"); err != nil {
		t.Fatalf("a newer release of the same line must be accepted: %v", err)
	}

	t.Run("a downgrade is refused", func(t *testing.T) {
		expectRefused(t, update("1.37.1-17.1"), "new version must be greater than the currently applied one")
		// A lower Kubernetes version under a higher release version is still a downgrade.
		_, err := validator(pathNode("cp1", "v1.37.2+rke2r1")).ValidateUpdate(ctx, pathRelease("1.0.0", "1.0.0"), pathRelease("1.36.6-9.1", "1.0.0"))
		expectRefused(t, err, "downgrade refused", "carries Kubernetes v1.36.6+rke2r1")
	})

	t.Run("a release of another line is refused", func(t *testing.T) {
		expectRefused(t, update("1.37.2-34.1"), "belongs to another line of releases (some-solution)", "of the line suse-core")
		expectRefused(t, update("1.37.2-33.1"), "another line of releases")
	})

	t.Run("a withdrawn release is refused with its reason", func(t *testing.T) {
		// 1.37.2-30.1-e3p.6 is lower than the applied one for the version rule: withdraw a higher one for this case.
		v := validator(objects()...)
		v.readFacts = func(ctx context.Context, registry, version string) (*release.Facts, error) {
			facts, err := pathFacts(ctx, registry, version)
			if err == nil && version == "1.37.2-32.1-e3p.1" {
				facts.Withdrawn, facts.WithdrawnReason = true, "Defective: broken"
			}
			return facts, err
		}
		_, err := v.ValidateUpdate(ctx, pathRelease(applied, applied), pathRelease("1.37.2-32.1-e3p.1", applied))
		expectRefused(t, err, "release 1.37.2-32.1-e3p.1 is withdrawn by its publisher and can not be applied: Defective: broken")
	})

	t.Run("a skipped Kubernetes minor version is refused", func(t *testing.T) {
		expectRefused(t, update("1.39.0-1.1"), "may not skip a Kubernetes minor version")
	})

	t.Run("a withdrawn release that is also older than the applied one is refused with both reasons", func(t *testing.T) {
		expectRefused(t, update("1.37.2-30.1-e3p.6"),
			`new version must be greater than the currently applied one ("1.37.2-30.1-e3p.10")`,
			"release 1.37.2-30.1-e3p.6 is withdrawn by its publisher and can not be applied",
			"RKE2 runs outside its SELinux domain. Use 1.37.2-30.1-e3p.7 or later")
	})

	t.Run("a downgrade whose registry does not answer is still refused as a downgrade", func(t *testing.T) {
		v := validator(objects()...)
		v.readFacts = func(context.Context, string, string) (*release.Facts, error) {
			return nil, errors.New("dial tcp: i/o timeout")
		}
		_, err := v.ValidateUpdate(ctx, pathRelease(applied, applied), pathRelease("1.37.1-17.1", applied))
		expectRefused(t, err, "new version must be greater than the currently applied one")
	})

	t.Run("a change of the component configuration alone is not looked up in a registry", func(t *testing.T) {
		v := validator(objects()...)
		v.readFacts = func(context.Context, string, string) (*release.Facts, error) {
			t.Error("the registry was asked about a version that is applied already")
			return nil, errors.New("unexpected")
		}
		warnings, err := v.ValidateUpdate(ctx, pathRelease(applied, applied), pathRelease(applied, applied))
		if err != nil || len(warnings) != 0 {
			t.Fatalf("unexpected answer: %v, warnings %v", err, warnings)
		}
	})
}

func controlPlaneNode(name string) *corev1.Node {
	node := pathNode(name, "v1.37.2+rke2r1")
	node.Labels = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
	return node
}

func TestRolloutOptionsAreValidated(t *testing.T) {
	ctx := context.Background()
	three := []client.Object{controlPlaneNode("cp1"), controlPlaneNode("cp2"), controlPlaneNode("cp3"), pathNode("worker1", "v1.37.2+rke2r1")}
	five := append([]client.Object{controlPlaneNode("cp4"), controlPlaneNode("cp5")}, three...)

	with := func(concurrency int32, timeout time.Duration) *lifecyclev1alpha1.Release {
		rel := pathRelease("1.37.2-32.1-e3p.1", "")
		if concurrency > 0 {
			rel.Spec.ControlPlaneConcurrency = &concurrency
		}
		if timeout > 0 {
			rel.Spec.DrainTimeout = &metav1.Duration{Duration: timeout}
		}
		return rel
	}

	if _, err := validator(three...).ValidateCreate(ctx, with(1, 10*time.Minute)); err != nil {
		t.Fatalf("one control plane node at a time and a drain timeout of 10 minutes must be accepted: %v", err)
	}

	_, err := validator(three...).ValidateCreate(ctx, with(2, 0))
	expectRefused(t, err, "controlPlaneConcurrency 2 would take etcd below its quorum", "3 control plane nodes, at most 1")

	if _, err = validator(five...).ValidateCreate(ctx, with(2, 0)); err != nil {
		t.Fatalf("two of five control plane nodes leave etcd its quorum: %v", err)
	}
	_, err = validator(five...).ValidateCreate(ctx, with(3, 0))
	expectRefused(t, err, "5 control plane nodes, at most 2")

	_, err = validator(three...).ValidateCreate(ctx, with(0, 10*time.Second))
	expectRefused(t, err, "drainTimeout must be between 1m0s and 6h0m0s, got 10s")
	_, err = validator(three...).ValidateCreate(ctx, with(0, 7*time.Hour))
	expectRefused(t, err, "drainTimeout must be between")

	// The same on an update of an applied Release.
	_, err = validator(three...).ValidateUpdate(ctx, pathRelease("1.37.2-30.1-e3p.10", "1.37.2-30.1-e3p.10"), func() *lifecyclev1alpha1.Release {
		rel := with(2, 0)
		rel.Status = pathRelease("x", "1.37.2-30.1-e3p.10").Status
		return rel
	}())
	expectRefused(t, err, "would take etcd below its quorum")
}

// C54: drain on for every node, drain off, and the two together.
func TestDrainEveryNodeAndDisableDrainContradict(t *testing.T) {
	ctx := context.Background()
	nodes := []client.Object{controlPlaneNode("cp1"), pathNode("worker1", "v1.37.2+rke2r1"), pathNode("worker2", "v1.37.2+rke2r1")}

	every := pathRelease("1.37.2-32.1-e3p.1", "")
	every.Spec.DrainEveryNode = true
	if _, err := validator(nodes...).ValidateCreate(ctx, every); err != nil {
		t.Fatalf("drain every node, also the only control plane node of a 1 + 2 cluster, must be accepted: %v", err)
	}

	off := pathRelease("1.37.2-32.1-e3p.1", "")
	off.Spec.DisableDrain = true
	if _, err := validator(nodes...).ValidateCreate(ctx, off); err != nil {
		t.Fatalf("drain off must be accepted: %v", err)
	}

	both := every.DeepCopy()
	both.Spec.DisableDrain = true
	_, err := validator(nodes...).ValidateCreate(ctx, both)
	expectRefused(t, err, "drainEveryNode and disableDrain contradict each other")

	update := both.DeepCopy()
	update.Status = pathRelease("x", "1.37.2-30.1-e3p.10").Status
	_, err = validator(nodes...).ValidateUpdate(ctx, pathRelease("1.37.2-30.1-e3p.10", "1.37.2-30.1-e3p.10"), update)
	expectRefused(t, err, "drainEveryNode and disableDrain contradict each other")

	// At the applied version only the component configuration may change; the drain is a rollout option.
	same := pathRelease("1.37.2-30.1-e3p.10", "1.37.2-30.1-e3p.10")
	changed := same.DeepCopy()
	changed.Spec.DrainEveryNode = true
	_, err = validator(nodes...).ValidateUpdate(ctx, same, changed)
	expectRefused(t, err, "must come with an increment of the version")
}

// C71: the time limit of the Kubernetes phase is off (unset or 0s) or between one minute and 24 hours.
func TestKubernetesNodeTimeoutIsValidated(t *testing.T) {
	ctx := context.Background()
	nodes := []client.Object{controlPlaneNode("cp1"), pathNode("worker1", "v1.37.2+rke2r1")}
	with := func(timeout *time.Duration) *lifecyclev1alpha1.Release {
		rel := pathRelease("1.37.2-32.1-e3p.1", "")
		if timeout != nil {
			rel.Spec.KubernetesNodeTimeout = &metav1.Duration{Duration: *timeout}
		}
		return rel
	}
	for _, ok := range []*time.Duration{nil, new(time.Duration(0)), new(time.Minute), new(20 * time.Minute), new(24 * time.Hour)} {
		if _, err := validator(nodes...).ValidateCreate(ctx, with(ok)); err != nil {
			t.Errorf("kubernetesNodeTimeout %v must be accepted: %v", ok, err)
		}
	}
	_, err := validator(nodes...).ValidateCreate(ctx, with(new(30*time.Second)))
	expectRefused(t, err, "kubernetesNodeTimeout must be 0s (no limit) or between 1m0s and 24h0m0s, got 30s")
	_, err = validator(nodes...).ValidateCreate(ctx, with(new(25*time.Hour)))
	expectRefused(t, err, "kubernetesNodeTimeout must be 0s (no limit) or between")
	_, err = validator(nodes...).ValidateCreate(ctx, with(new(-time.Minute)))
	expectRefused(t, err, "kubernetesNodeTimeout must be 0s (no limit) or between")
}
