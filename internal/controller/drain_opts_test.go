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
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const drainLabelTrue = "true"

func drainNodes(controlPlanes, workers int) []client.Object {
	out := make([]client.Object, 0, controlPlanes+workers)
	for i := range controlPlanes {
		out = append(out, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cp%d", i), Labels: map[string]string{plan.ControlPlaneLabel: drainLabelTrue}}})
	}
	for i := range workers {
		out = append(out, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("w%d", i)}})
	}
	return out
}

// C54 (J-UPGRADE-04, "with drain on, no pod is killed without eviction"): by default a role with one node is cordoned
// only; drainEveryNode drains it too; disableDrain drains nothing.
func TestDrainOptions(t *testing.T) {
	for _, c := range []struct {
		name                string
		cps, workers        int
		every, off          bool
		wantCP, wantWorkers bool
	}{
		{"3 + 2, default", 3, 2, false, false, true, true},
		{"3 + 1, default: the only worker is cordoned only", 3, 1, false, false, true, false},
		{"1 + 2, default: the only control plane node is cordoned only", 1, 2, false, false, false, true},
		{"1 + 0, default", 1, 0, false, false, false, false},
		{"3 + 1, every node", 3, 1, true, false, true, true},
		{"1 + 2, every node", 1, 2, true, false, true, true},
		{"1 + 0, every node", 1, 0, true, false, true, true},
		{"3 + 2, drain off", 3, 2, false, true, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &ReleaseReconciler{Client: testutil.NewFakeClient(testutil.NewTestScheme(), drainNodes(c.cps, c.workers)...)}
			rel := &lifecyclev1alpha1.Release{Spec: lifecyclev1alpha1.ReleaseSpec{DrainEveryNode: c.every, DisableDrain: c.off}}
			got, err := r.parseDrainOpts(context.Background(), rel)
			if err != nil {
				t.Fatal(err)
			}
			if *got != (upgrade.DrainOpts{ControlPlane: c.wantCP, Worker: c.wantWorkers}) {
				t.Errorf("got %+v, want control plane %v, workers %v", *got, c.wantCP, c.wantWorkers)
			}
		})
	}
}
