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

package controller

import (
	"context"
	"testing"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// L50, finding 6: the node probe plans made for a first Release stayed behind when that Release was deleted.

const (
	c56Namespace = "elemental-system"
	c56Registry  = "registry.example.com/release"
	c56Live      = "platform"
)

func c56Plan(name, releaseName, version string) *upgradecattlev1.Plan {
	labels := map[string]string{lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(version)}
	if releaseName != "" {
		labels[lifecyclev1alpha1.ReleaseNameLabel] = releaseName
	}
	return &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: plan.Namespace, Labels: labels}}
}

func c56Release(name, version string) *lifecyclev1alpha1.Release {
	return &lifecyclev1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c56Namespace},
		Spec:       lifecyclev1alpha1.ReleaseSpec{Version: version, Registry: c56Registry},
	}
}

func c56Exists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: plan.Namespace, Name: name}, &upgradecattlev1.Plan{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get plan %s: %v", name, err)
	}
	return err == nil
}

// The L50 shape: two first Releases were written and deleted one after the other (A1); each left the probe plan of
// its version. After the delete of the second, its reconcile (the Release is not found) removes both.
func TestProbePlansOfDeletedFirstReleasesAreRemoved(t *testing.T) {
	otherLine := plan.NodeProbeName("1.37.2-99.1-fixture-other-line")
	installed := plan.NodeProbeName("1.37.2-42.1-e3p.5")
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		c56Plan(otherLine, "e3p-l50-c1-release", "1.37.2-99.1-fixture-other-line"),
		c56Plan(installed, "e3p-l50-c1-release", "1.37.2-42.1-e3p.5"))
	r := &ReleaseReconciler{Client: c, Scheme: c.Scheme()}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: c56Namespace, Name: "e3p-l50-c1-release"}}); err != nil {
		t.Fatalf("reconcile of a deleted Release: %v", err)
	}
	if c56Exists(t, c, otherLine) || c56Exists(t, c, installed) {
		t.Fatalf("the probe plans of the deleted Release are still there: %v %v", c56Exists(t, c, otherLine), c56Exists(t, c, installed))
	}
}

// Only probe plans of Releases that are gone: the probe plan of the Release that exists stays, and so does every
// other plan of a deleted Release (an upgrade plan may be at work on a node) and any plan without the release label.
func TestOnlyProbePlansOfMissingReleasesAreRemoved(t *testing.T) {
	liveProbe := plan.NodeProbeName("1.37.2-42.1-e3p.6")
	goneProbe := plan.NodeProbeName("1.37.2-42.1-e3p.5")
	goneOS := plan.OSPlanName("16.1-79.91-e3p.1", true)
	unlabelled := plan.NodeProbeName("1.0.0")
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		c56Release(c56Live, "1.37.2-42.1-e3p.6"),
		c56Plan(liveProbe, c56Live, "1.37.2-42.1-e3p.6"),
		c56Plan(goneProbe, "first", "1.37.2-42.1-e3p.5"),
		c56Plan(goneOS, "first", "1.37.2-42.1-e3p.5"),
		c56Plan(unlabelled, "", "1.0.0"))
	r := &ReleaseReconciler{Client: c, Scheme: c.Scheme()}

	if err := r.removeOrphanProbePlans(context.Background()); err != nil {
		t.Fatalf("removeOrphanProbePlans: %v", err)
	}
	want := map[string]bool{liveProbe: true, goneProbe: false, goneOS: true, unlabelled: true}
	for name, kept := range want {
		if got := c56Exists(t, c, name); got != kept {
			t.Errorf("plan %s: exists %v, want %v", name, got, kept)
		}
	}
	// Nothing left to do: a second pass changes nothing and does not fail
	if err := r.removeOrphanProbePlans(context.Background()); err != nil {
		t.Fatalf("second pass: %v", err)
	}
}

// A probe plan whose Release is gone, seen by the plan watch (for example when the controller starts again after the
// Release was deleted), leads to the reconcile that removes it. A plan of a Release that exists maps to that Release;
// other plans of a missing Release map to nothing, as before.
func TestPlanWatchLeadsAnOrphanProbePlanToItsRemoval(t *testing.T) {
	orphan := c56Plan(plan.NodeProbeName("1.37.2-42.1-e3p.5"), "first", "1.37.2-42.1-e3p.5")
	orphanOS := c56Plan(plan.OSPlanName("16.1-79.91-e3p.1", false), "first", "1.37.2-42.1-e3p.5")
	live := c56Plan(plan.NodeProbeName("1.37.2-42.1-e3p.6"), c56Live, "1.37.2-42.1-e3p.6")
	c := testutil.NewFakeClient(testutil.NewTestScheme(), c56Release(c56Live, "1.37.2-42.1-e3p.6"), orphan, orphanOS, live)
	r := &ReleaseReconciler{Client: c, Scheme: c.Scheme()}
	ctx := context.Background()

	if got := r.mapPlanToRelease(ctx, live); len(got) != 1 || got[0].Name != c56Live || got[0].Namespace != c56Namespace {
		t.Fatalf("the plan of a Release that exists: %v", got)
	}
	if got := r.mapPlanToRelease(ctx, orphanOS); len(got) != 0 {
		t.Fatalf("an upgrade plan of a missing Release maps to nothing: %v", got)
	}
	got := r.mapPlanToRelease(ctx, orphan)
	if len(got) != 1 || got[0].Name != "first" {
		t.Fatalf("an orphan probe plan maps to a request for its Release: %v", got)
	}
	if _, err := r.Reconcile(ctx, got[0]); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if c56Exists(t, c, orphan.Name) || !c56Exists(t, c, orphanOS.Name) || !c56Exists(t, c, live.Name) {
		t.Fatalf("after the reconcile: orphan probe %v (want false), orphan OS plan %v (want true), live probe %v (want true)",
			c56Exists(t, c, orphan.Name), c56Exists(t, c, orphanOS.Name), c56Exists(t, c, live.Name))
	}
}
