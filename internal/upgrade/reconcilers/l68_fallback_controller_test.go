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
	"testing"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// L68 (lab, 3 + 2): the second control plane node fell back from its trial boot. The third was held because the
// system-upgrade-controller ran on it (upgraded last). After the fallback the controller move went on: it cordoned the
// held node, evicted the controller and let the node go, and the plan upgraded it although the upgrade had stopped.
func TestAfterAFallbackTheNodeOfTheUpgradeControllerStaysHeldAndTheControllerIsNotMoved(t *testing.T) {
	plan := l58Desired()
	plan.Status.LatestHash = l58Hash
	plan.Annotations = map[string]string{reconcilers.TrialFallbacksAnnotation: `[{"node":"cp2","message":"` + c58FallbackMessage + `","uncordoned":true}]`}
	cp2 := l58Node(l58CP2, true, false)
	cp2.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	cp3 := l58Node(l58CP3, true, false)
	cp3.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	cp3.Annotations = map[string]string{reconcilers.UpgradeControllerHoldAnnotation: l58Plan}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), plan,
		l58Node(l58CP1, true, true), cp2, cp3, l58Node(l58W1, false, false), l58Controller("suc-a", l58CP3, false))
	rec := l58Reconciler(c, l58At)

	result, err := rec.Reconcile(context.Background(), l58Desired())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("the plan stays failed with the fallback: %+v", result.Status)
	}
	node := l58Get(t, c, l58CP3)
	if !l58Held(node) {
		t.Errorf("the node of the controller stays held after the fallback: labels %v, annotations %v", node.Labels, node.Annotations)
	}
	if node.Spec.Unschedulable || node.Annotations[reconcilers.UpgradeControllerCordonAnnotation] != "" {
		t.Errorf("the node of the controller is not cordoned for a move after the fallback")
	}
	if got := l58Pods(t, c); len(got) != 1 || got[0] != "suc-a" {
		t.Errorf("the controller is not evicted after the fallback: %v", got)
	}
}
