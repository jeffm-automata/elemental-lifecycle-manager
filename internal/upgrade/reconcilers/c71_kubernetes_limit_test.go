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
	"strings"
	"testing"
	"time"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

// C71 (L68/L69 F2): RKE2 stopped on a worker during the Kubernetes phase. All nodes already run the version, so the
// phase creates no plan and waits for the worker to be ready; without a limit it waits for as long as it takes.

const c71Version = "v1.37.2+rke2r1"

type c71Clock struct{ now time.Time }

func (c *c71Clock) Now() time.Time { return c.now }

type c71Setup struct {
	client     client.Client
	reconciler *reconcilers.KubernetesReconciler
	config     *upgrade.Config
	clock      *c71Clock
	planCalls  *int
}

func c71Node(name string, controlPlane, ready bool) *corev1.Node {
	node := testutil.NewTestNode(name, controlPlane, testutil.WithVersion(c71Version))
	if !ready {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, Reason: "NodeStatusUnknown"}}
	}
	return node
}

// newC71Setup builds the phase over a 3 + 2 cluster whose worker w1 is not ready.
func newC71Setup(t *testing.T, limit time.Duration, extra ...client.Object) *c71Setup {
	t.Helper()
	objects := make([]client.Object, 0, 5+len(extra))
	objects = append(objects,
		c71Node("cp1", true, true), c71Node("cp2", true, true), c71Node("cp3", true, true),
		c71Node("w1", false, false), c71Node("w2", false, true),
	)
	objects = append(objects, extra...)
	fakeClient := testutil.NewFakeClient(testutil.NewTestScheme(), objects...)

	calls := 0
	planRec := testutil.NewMockPlanReconciler()
	planRec.ReconcileFn = func(context.Context, *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
		calls++
		return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: "applying"}}, nil
	}
	packaged := testutil.NewMockPackagedComponentsHandler()
	packaged.ReconcileAvailabilityFn = func(context.Context, string, *reconcilers.PackagedComponentsSnapshot) (*upgrade.PhaseStatus, error) {
		return &upgrade.PhaseStatus{State: lifecyclev1alpha1.K8sPackagedComponentsAvailable}, nil
	}

	clock := &c71Clock{now: time.Date(2026, 12, 28, 5, 35, 42, 0, time.UTC)}
	rec := reconcilers.NewKubernetesReconciler(fakeClient, planRec, packaged)
	rec.Now = clock.Now

	config := testutil.NewTestConfig(testutil.WithKubernetes("registry.example.com/rke2:"+c71Version, c71Version))
	config.KubernetesNodeTimeout = limit
	return &c71Setup{client: fakeClient, reconciler: rec, config: config, clock: clock, planCalls: &calls}
}

func (s *c71Setup) reconcile(t *testing.T) *upgrade.PhaseStatus {
	t.Helper()
	status, err := s.reconciler.Reconcile(context.Background(), s.config)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return status
}

func (s *c71Setup) node(t *testing.T, name string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := s.client.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
		t.Fatalf("reading node %s: %v", name, err)
	}
	return node
}

func (s *c71Setup) setReady(t *testing.T, name string) {
	t.Helper()
	node := s.node(t, name)
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := s.client.Status().Update(context.Background(), node); err != nil {
		t.Fatalf("making node %s ready: %v", name, err)
	}
}

// untouched checks that the phase changed nothing on the nodes besides its own record: no cordon, no plan label.
func (s *c71Setup) untouched(t *testing.T) {
	t.Helper()
	nodes := &corev1.NodeList{}
	if err := s.client.List(context.Background(), nodes); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes.Items {
		if node.Spec.Unschedulable {
			t.Errorf("node %s was cordoned", node.Name)
		}
		for key := range node.Labels {
			if strings.HasPrefix(key, "plan.upgrade.cattle.io/") {
				t.Errorf("node %s got label %s", node.Name, key)
			}
		}
	}
	plans := &upgradecattlev1.PlanList{}
	if err := s.client.List(context.Background(), plans); err != nil {
		t.Fatal(err)
	}
	if len(plans.Items) != 0 || *s.planCalls != 0 {
		t.Errorf("plans were reconciled: %d plans, %d calls", len(plans.Items), *s.planCalls)
	}
}

func TestKubernetesPhaseWithoutLimitWaitsAsBefore(t *testing.T) {
	s := newC71Setup(t, 0)

	for _, after := range []time.Duration{0, 16 * time.Minute, 48 * time.Hour} {
		s.clock.now = s.clock.now.Add(after)
		status := s.reconcile(t)
		if status.State != lifecyclev1alpha1.UpgradeInProgress {
			t.Fatalf("after %s: state %s, want InProgress: %s", after, status.State, status.Message)
		}
		want := "All nodes already run Kubernetes " + c71Version + ", waiting for them to be ready and schedulable: w1 (not ready)"
		if status.Message != want {
			t.Fatalf("message %q, want %q", status.Message, want)
		}
	}
	if _, ok := s.node(t, "w1").Annotations[reconcilers.KubernetesWaitAnnotation]; ok {
		t.Error("without a limit the phase writes no record on the node")
	}
	s.untouched(t)
}

func TestKubernetesPhaseFailsWithTheNodeOnceTheLimitIsReached(t *testing.T) {
	s := newC71Setup(t, 10*time.Minute)
	start := s.clock.now

	status := s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.HasSuffix(status.Message, ": w1 (not ready)") {
		t.Fatalf("first look: %s %q", status.State, status.Message)
	}
	if _, ok := s.node(t, "w1").Annotations[reconcilers.KubernetesWaitAnnotation]; !ok {
		t.Fatal("the phase records since when it waits for w1")
	}
	for _, other := range []string{"cp1", "cp2", "cp3", "w2"} {
		if _, ok := s.node(t, other).Annotations[reconcilers.KubernetesWaitAnnotation]; ok {
			t.Errorf("node %s is not waited for but has a record", other)
		}
	}

	s.clock.now = start.Add(10*time.Minute - time.Second)
	if status = s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("one second before the limit: %s %q", status.State, status.Message)
	}

	// A restart of the Lifecycle Manager (a new reconciler) keeps the time: it is on the node.
	restarted := reconcilers.NewKubernetesReconciler(s.client, testutil.NewMockPlanReconciler(), testutil.NewMockPackagedComponentsHandler())
	restarted.Now = s.clock.Now
	s.reconciler = restarted
	s.clock.now = start.Add(10 * time.Minute)
	status = s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("at the limit: state %s, want Failed: %q", status.State, status.Message)
	}
	for _, want := range []string{
		"waited longer than its limit of 10m0s (kubernetesNodeTimeout) for: w1 (not ready; waited for since 2026-12-28T05:35:42Z)",
		"Nothing else is upgraded while it has failed",
		"repair the node (for example start the RKE2 service on it, rke2-server or rke2-agent) or remove it from the cluster; the phase then goes on by itself",
		"To wait another 10m0s, request a retry (annotation " + lifecyclev1alpha1.RetryRequestedAnnotation,
	} {
		if !strings.Contains(status.Message, want) {
			t.Errorf("message %q lacks %q", status.Message, want)
		}
	}

	// The failure holds, with the same message (one warning event, not one per reconcile), and nothing is touched.
	s.clock.now = start.Add(25 * time.Minute)
	again := s.reconcile(t)
	if again.State != lifecyclev1alpha1.UpgradeFailed || again.Message != status.Message {
		t.Fatalf("later: %s %q, want the same failure", again.State, again.Message)
	}
	s.untouched(t)
}

func TestARetryOnRequestGivesTheNodeTheLimitAgain(t *testing.T) {
	s := newC71Setup(t, 10*time.Minute)
	s.config.RetryRequest = "2026-12-28T05:00:00Z" // a request seen before the phase, e.g. the retry of an OS fallback
	start := s.clock.now

	s.reconcile(t)
	s.clock.now = start.Add(11 * time.Minute)
	if status := s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("at the limit: %s %q", status.State, status.Message)
	}

	// The user asks for a retry (the page's button, or kubectl annotate): the phase waits again, for the full limit.
	s.config.RetryRequest = "2026-12-28T05:47:00Z"
	status := s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.HasSuffix(status.Message, ": w1 (not ready)") {
		t.Fatalf("after the retry: %s %q, want InProgress", status.State, status.Message)
	}
	retriedAt := s.clock.now

	s.clock.now = retriedAt.Add(9 * time.Minute)
	if status = s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("9 min after the retry: %s %q", status.State, status.Message)
	}
	s.clock.now = retriedAt.Add(10 * time.Minute)
	status = s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeFailed || !strings.Contains(status.Message, "waited for since 2026-12-28T05:46:42Z") {
		t.Fatalf("10 min after the retry: %s %q, want Failed since the retry", status.State, status.Message)
	}
	s.untouched(t)
}

func TestANodeThatComesBackClearsTheFailureWithoutARequest(t *testing.T) {
	s := newC71Setup(t, 10*time.Minute)
	start := s.clock.now

	s.reconcile(t)
	s.clock.now = start.Add(15 * time.Minute)
	if status := s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeFailed {
		t.Fatalf("at the limit: %s", status.State)
	}

	// RKE2 is started again on w1: the next reconcile finds every node ready, and the phase completes.
	s.setReady(t, "w1")
	status := s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeSucceeded {
		t.Fatalf("after the node came back: %s %q, want Succeeded", status.State, status.Message)
	}
	if _, ok := s.node(t, "w1").Annotations[reconcilers.KubernetesWaitAnnotation]; ok {
		t.Error("the record goes once the node is no longer waited for")
	}
	s.untouched(t)
}

func TestTheLimitCountsForTheNodeAnUpgradeJobWaitsFor(t *testing.T) {
	// A plan runs (the nodes run an older version); its job applies on w1, which is not ready.
	cpPlan := plan.KubernetesControlPlane("release", "1.0.0", c71Version, false)
	cpPlan.Status.Applying = []string{"w1"}
	s := newC71Setup(t, 10*time.Minute, cpPlan)
	nodes := &corev1.NodeList{}
	if err := s.client.List(context.Background(), nodes); err != nil {
		t.Fatal(err)
	}
	for i := range nodes.Items {
		nodes.Items[i].Status.NodeInfo.KubeletVersion = "v1.36.0+rke2r1"
		if err := s.client.Status().Update(context.Background(), &nodes.Items[i]); err != nil {
			t.Fatal(err)
		}
	}
	start := s.clock.now

	if status := s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("first look: %s %q", status.State, status.Message)
	}
	s.clock.now = start.Add(10 * time.Minute)
	status := s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeFailed ||
		!strings.Contains(status.Message, "w1 (not ready, its upgrade job of plan "+cpPlan.Name+" waits for it; waited for since 2026-12-28T05:35:42Z)") {
		t.Fatalf("at the limit: %s %q", status.State, status.Message)
	}

	// The same job on a node that is ready is the job's to bring through: no limit counts.
	s.setReady(t, "w1")
	s.clock.now = start.Add(time.Hour)
	if status = s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("job on a ready node: %s %q, want InProgress", status.State, status.Message)
	}
	if _, ok := s.node(t, "w1").Annotations[reconcilers.KubernetesWaitAnnotation]; ok {
		t.Error("the record goes once the node is ready")
	}
}

func TestSwitchingTheLimitOffRemovesTheRecords(t *testing.T) {
	s := newC71Setup(t, 10*time.Minute)
	s.reconcile(t)
	if _, ok := s.node(t, "w1").Annotations[reconcilers.KubernetesWaitAnnotation]; !ok {
		t.Fatal("no record with a limit")
	}

	s.config.KubernetesNodeTimeout = 0
	s.clock.now = s.clock.now.Add(time.Hour)
	if status := s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress {
		t.Fatalf("without the limit: %s %q", status.State, status.Message)
	}
	if _, ok := s.node(t, "w1").Annotations[reconcilers.KubernetesWaitAnnotation]; ok {
		t.Error("the record stays after the limit was switched off")
	}
}
