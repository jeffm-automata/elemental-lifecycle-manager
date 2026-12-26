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
	"encoding/json"
	"testing"
	"time"

	upgradeapi "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

func l59Plan(t *testing.T, c client.Client) *upgradecattlev1.Plan {
	t.Helper()
	p := &upgradecattlev1.Plan{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: plan.Namespace, Name: l58Plan}, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func l59Records(t *testing.T, c client.Client) []reconcilers.ControllerMove {
	t.Helper()
	value := l59Plan(t, c).Annotations[reconcilers.UpgradeControllerMoveAnnotation]
	if value == "" {
		return nil
	}
	var records []reconcilers.ControllerMove
	if err := json.Unmarshal([]byte(value), &records); err != nil {
		t.Fatalf("the record is a list, one entry per node: %q: %v", value, err)
	}
	return records
}

// l59Limited is the first control plane plan while the OS image is pulled in advance: limited to the named hosts.
func l59Limited(hosts ...string) *upgradecattlev1.Plan {
	p := l58Desired()
	plan.OnlyNodes(p, hosts)
	return p
}

func l59Upgrade(t *testing.T, c client.Client, names ...string) {
	t.Helper()
	for _, name := range names {
		node := l58Get(t, c, name)
		node.Labels[upgradeapi.LabelPlanName(l58Plan)] = l58Hash
		if err := c.Update(context.Background(), node); err != nil {
			t.Fatal(err)
		}
	}
}

func l59Reconcile(t *testing.T, rec *reconcilers.SUCPlanReconciler, desired *upgradecattlev1.Plan) *reconcilers.PlanResult {
	t.Helper()
	result, err := rec.Reconcile(context.Background(), desired)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// Lab run L58, U1 and U2: the first control plane plan was limited to the controller's node (the only one that had
// pulled the OS image). Counted over that limit no other node was left, so the controller was moved at once, onto a
// node the plan had still to take, whose reboot then stopped it. Now the other nodes are counted over the plan's full
// selector: the node stays held and nothing is evicted until they are upgraded.
func TestTheLimitedFirstPlanDoesNotMoveTheControllerBeforeTheOtherNodes(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(),
		l58Node(l58CP1, true, false), l58Node(l58CP2, true, false), l58Node(l58CP3, true, false), l58Node(l58W1, false, false),
		l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	result := l59Reconcile(t, rec, l59Limited(l58CP1))
	node := l58Get(t, c, l58CP1)
	if !l58Held(node) || node.Spec.Unschedulable || evicted(node) != "" || len(l58Pods(t, c)) != 1 {
		t.Fatalf("held, not cordoned, not evicted while cp2 and cp3 are still to come: %v %v", node.Labels, node.Annotations)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("in progress: %+v", result.Status)
	}
	l58MustContain(t, result.Status.Message, "Node cp1 is upgraded last")

	// The plan takes every node now; cp2 is upgraded, cp3 not yet: still held.
	p := l59Plan(t, c)
	plan.AnyNodes(p)
	p.Status.LatestHash = l58Hash
	if err := c.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	l59Upgrade(t, c, l58CP2)
	l59Reconcile(t, rec, l58Desired())
	if node := l58Get(t, c, l58CP1); !l58Held(node) || evicted(node) != "" {
		t.Fatalf("held while cp3 is still to come")
	}

	// cp3 upgraded: now the controller is evicted, and wherever it goes the node is upgraded (cp2, cp3) or not in
	// the plan (w1).
	l59Upgrade(t, c, l58CP3)
	l59Reconcile(t, rec, l58Desired())
	if node := l58Get(t, c, l58CP1); evicted(node) == "" || len(l58Pods(t, c)) != 0 {
		t.Fatalf("evicted once the other nodes are upgraded: %v", node.Annotations)
	}
}

// After a move, the controller runs on a node the plan has still to take (here: it was moved by somebody else, or by a
// record from L58's build, which kept one decision per plan): that node is held as well, and the controller is moved
// off it before its turn. The record of the first node (L58's single object) is still read.
func TestAFurtherNodeOfThePlanIsHeldWhenTheControllerSitsOnIt(t *testing.T) {
	p := l58Desired()
	p.Status.LatestHash = l58Hash
	p.Annotations = map[string]string{reconcilers.UpgradeControllerMoveAnnotation: `{"node":"cp1","pod":"suc-a","moved":true,"to":"cp2"}`}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), p,
		l58Node(l58CP1, true, true), l58Node(l58CP2, true, false), l58Node(l58CP3, true, false), l58Node(l58W1, false, false),
		l58Controller("suc-b", l58CP2, false))
	rec := l58Reconciler(c, l58At)

	result := l59Reconcile(t, rec, l58Desired())
	if !l58Held(l58Get(t, c, l58CP2)) {
		t.Fatalf("cp2, still to be upgraded and running the controller, is held")
	}
	if len(l58Pods(t, c)) != 1 {
		t.Fatalf("nothing evicted while cp3 is still to come")
	}
	l58MustContain(t, result.Status.Message, "Node cp2 is upgraded last")

	// cp3 upgraded: the controller is evicted from cp2; it may go to cp1 or cp3 (upgraded) or w1 (not in the plan).
	l59Upgrade(t, c, l58CP3)
	l59Reconcile(t, rec, l58Desired())
	if evicted(l58Get(t, c, l58CP2)) == "" {
		t.Fatalf("evicted from cp2 before its turn")
	}
	if err := c.Create(context.Background(), l58Controller("suc-c", l58CP3, false)); err != nil {
		t.Fatal(err)
	}
	rec.Now = func() time.Time { return l58At.Add(30 * time.Second) }
	l59Reconcile(t, rec, l58Desired())
	l58AssertLetGo(t, l58Get(t, c, l58CP2))

	records := l59Records(t, c)
	if len(records) != 2 || records[0].Node != l58CP1 || records[1].Node != l58CP2 || !records[1].Moved || records[1].To != l58CP3 {
		t.Fatalf("one record per node, the first kept: %+v", records)
	}
}

// A node decided already (let go for its upgrade) that the controller comes back to before the node is taken is not
// held a second time: the two must not chase each other. The status says so.
func TestANodeDecidedAlreadyIsNotHeldAgain(t *testing.T) {
	p := l58Desired()
	p.Status.LatestHash = l58Hash
	p.Annotations = map[string]string{reconcilers.UpgradeControllerMoveAnnotation: `[{"node":"cp1","pod":"suc-a","moved":true,"to":"cp2"}]`}
	c := testutil.NewFakeClient(testutil.NewTestScheme(), p,
		l58Node(l58CP1, true, false), l58Node(l58CP2, true, true), l58Controller("suc-b", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	result := l59Reconcile(t, rec, l58Desired())
	if l58Held(l58Get(t, c, l58CP1)) || len(l58Pods(t, c)) != 1 {
		t.Fatalf("not held again, nothing evicted")
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("in progress until cp1 is upgraded: %+v", result.Status)
	}
	l58MustContain(t, result.Status.Message, "runs on node cp1 again, which was let go for its upgrade already",
		"Waiting for the system-upgrade-controller to take node cp1")
}

// The only other node that could take the controller is one the plan has still to upgrade, kept away by a fallback for
// now: the controller is not moved onto it (its reboot would stop the controller later); the node waits, held.
func TestTheControllerIsNotMovedOntoANodeThePlanHasStillToTake(t *testing.T) {
	cp2 := l58Node(l58CP2, true, false)
	cp2.Labels[upgradeapi.LabelPlanName(l58Plan)] = c59Disabled
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Complete(), l58Node(l58CP1, true, false), cp2, l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)

	result := l59Reconcile(t, rec, l58Desired())
	node := l58Get(t, c, l58CP1)
	if !l58Held(node) || node.Spec.Unschedulable || evicted(node) != "" || len(l58Pods(t, c)) != 1 {
		t.Fatalf("held and waiting, not evicted: %v %v", node.Labels, node.Annotations)
	}
	if result.Status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("in progress: %+v", result.Status)
	}
	l58MustContain(t, result.Status.Message, "no node that is upgraded or outside the plan can take it yet")
	if got := l58Get(t, c, l58CP2); got.Annotations[reconcilers.UpgradeControllerHoldAnnotation] != "" {
		t.Errorf("the fallback's node is not taken over")
	}

	// The fallback is retried and cp2 upgraded: the controller is moved now.
	cp2 = l58Get(t, c, l58CP2)
	cp2.Labels[upgradeapi.LabelPlanName(l58Plan)] = l58Hash
	if err := c.Update(context.Background(), cp2); err != nil {
		t.Fatal(err)
	}
	l59Reconcile(t, rec, l58Desired())
	if evicted(l58Get(t, c, l58CP1)) == "" {
		t.Fatalf("evicted once a safe node exists")
	}
}

// A node outside the plan (a worker, for the control plane plan) is a safe place for the controller even when it is
// not upgraded yet: the worker plan moves the controller off it again before that node's turn.
func TestANodeOutsideThePlanIsASafePlace(t *testing.T) {
	c := testutil.NewFakeClient(testutil.NewTestScheme(), l58Complete(),
		l58Node(l58CP1, true, false), l58Node(l58W1, false, false), l58Controller("suc-a", l58CP1, false))
	rec := l58Reconciler(c, l58At)
	l59Reconcile(t, rec, l58Desired())
	if evicted(l58Get(t, c, l58CP1)) == "" {
		t.Fatalf("moved to the worker")
	}
}
