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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	c55Kubelet   = "v1.37.2+rke2r1"
	c55OldImage  = "registry.example.com/os:16.1-79.85-e3p.1"
	c55NewImage  = "registry.example.com/os:16.1-79.91-e3p.1"
	c55NewerKube = "v1.38.0+rke2r1"
	c55Marker    = "marker"
)

var c55T0 = time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)

// c55Node is a node of the given kubelet version, created at the given minute after c55T0.
func c55Node(name, uid, kubelet string, minute int) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), CreationTimestamp: metav1.NewTime(c55T0.Add(time.Duration(minute) * time.Minute)),
			Labels: map[string]string{corev1.LabelHostname: name, plan.ControlPlaneLabel: labelTrue}},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubelet}},
	}
}

// c55Pod is the finished probe pod on a node, created at the given minute after c55T0, with the image as its answer.
func c55Pod(name, node, image string, minute int) *corev1.Pod {
	pod := probePod(node, onImage(image))
	pod.Name = name
	pod.CreationTimestamp = metav1.NewTime(c55T0.Add(time.Duration(minute) * time.Minute))
	return pod
}

type c55Setup struct {
	client client.Client
	k8s    *reconcilers.KubernetesReconciler
	config *upgrade.Config
}

// newC55Setup is a Replace upgrade whose target keeps the Kubernetes version and changes only the OS image (L49).
func newC55Setup(withAsk bool, objects ...client.Object) *c55Setup {
	s := &c55Setup{client: testutil.NewFakeClient(testutil.NewTestScheme(), objects...)}
	s.config = testutil.NewTestConfig(testutil.WithOS(c55NewImage, "16.1-79.91-e3p.1"), testutil.WithKubernetes("registry.example.com/rke2", c55Kubelet))
	s.config.UpgradeStrategy = lifecyclev1alpha1.UpgradeStrategyReplace
	fail := &testutil.MockPlanReconciler{ReconcileFn: func(context.Context, *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
		panic("the Replace strategy reconciles no upgrade plan")
	}}
	osRec := reconcilers.NewOSReconciler(s.client, fail)
	osRec.ProbeImage = probeLCMImage
	osRec.Now = func() time.Time { return c55T0.Add(time.Hour) }
	s.k8s = reconcilers.NewKubernetesReconciler(s.client, fail, &testutil.MockPackagedComponentsHandler{})
	if withAsk {
		s.k8s.Ask = osRec.AskNodes
	}
	return s
}

func (s *c55Setup) reconcile(t *testing.T) *upgrade.PhaseStatus {
	t.Helper()
	status, err := s.k8s.Reconcile(context.Background(), s.config)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func (s *c55Setup) probePlanExists(t *testing.T) bool {
	t.Helper()
	p := &upgradecattlev1.Plan{}
	err := s.client.Get(context.Background(), client.ObjectKey{Namespace: plan.Namespace, Name: plan.NodeProbeName(s.config.ReleaseVersion)}, p)
	return err == nil
}

func (s *c55Setup) create(t *testing.T, objects ...client.Object) {
	t.Helper()
	for _, o := range objects {
		if err := s.client.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func (s *c55Setup) delete(t *testing.T, objects ...client.Object) {
	t.Helper()
	for _, o := range objects {
		if err := s.client.Delete(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

// L49, finding 1: a replacement that keeps the Kubernetes version. Every old node runs the target kubelet; it was
// reported Applied before the first machine was replaced. Now an old machine does not count, a new one counts once it
// has said that it runs the image of the release, and the phase succeeds only when the last old machine is gone.
func TestReplaceWithTheSameKubernetesVersionWaitsForTheNewMachines(t *testing.T) {
	old := []*corev1.Node{c55Node("cp-a", "a", c55Kubelet, 0), c55Node("cp-b", "b", c55Kubelet, 0), c55Node("cp-c", "c", c55Kubelet, 0)}
	s := newC55Setup(true, old[0], old[1], old[2])

	status := s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "0 of 3 are machines of release v1.0.0") ||
		!strings.Contains(status.Message, "3 have not said yet") {
		t.Fatalf("before any answer: %+v", status)
	}
	if !s.probePlanExists(t) {
		t.Fatal("the nodes must be asked with the probe plan")
	}

	// The old machines answer with the image of the release they were made from.
	s.create(t, c55Pod("p-a", "cp-a", c55OldImage, 1), c55Pod("p-b", "cp-b", c55OldImage, 1), c55Pod("p-c", "cp-c", c55OldImage, 1))
	if status = s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "0 of 3 are machines") ||
		strings.Contains(status.Message, "not said") {
		t.Fatalf("old machines on the target kubelet must not count: %+v", status)
	}

	// The first new machine joins (surge 1): not counted until it has answered.
	s.create(t, c55Node("cp-d", "d", c55Kubelet, 10))
	if status = s.reconcile(t); !strings.Contains(status.Message, "0 of 4 are machines") || !strings.Contains(status.Message, "1 have not said yet") {
		t.Fatalf("a new machine that has not answered: %+v", status)
	}
	s.create(t, c55Pod("p-d", "cp-d", c55NewImage, 11))
	if status = s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "1 of 4 are machines") {
		t.Fatalf("one new machine: %+v", status)
	}

	// Two more replaced; one old machine is left.
	s.delete(t, old[0], old[1])
	s.create(t, c55Node("cp-e", "e", c55Kubelet, 20), c55Node("cp-f", "f", c55Kubelet, 30),
		c55Pod("p-e", "cp-e", c55NewImage, 21), c55Pod("p-f", "cp-f", c55NewImage, 31))
	if status = s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "3 of 4 are machines") {
		t.Fatalf("the last old machine is still there: %+v", status)
	}

	s.delete(t, old[2])
	status = s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeSucceeded ||
		status.Message != "All 3 nodes are machines of release v1.0.0: Kubernetes "+c55Kubelet+", operating system image "+c55NewImage+" (replaced)" {
		t.Fatalf("every node new: %+v", status)
	}
	if s.probePlanExists(t) {
		t.Error("the probe plan is removed once every node has answered")
	}
}

// A replacement that changes the Kubernetes version as well: the kubelet alone is not enough either; a node also has
// to run the image of the release.
func TestReplaceWithANewKubernetesVersionAlsoComparesTheImage(t *testing.T) {
	s := newC55Setup(true,
		c55Node("cp-a", "a", c55NewerKube, 0), c55Pod("p-a", "cp-a", c55OldImage, 1),
		c55Node("cp-b", "b", c55NewerKube, 0), c55Pod("p-b", "cp-b", c55NewImage, 1),
		c55Node("cp-c", "c", c55Kubelet, 0), c55Pod("p-c", "cp-c", c55NewImage, 1))
	s.config.Kubernetes.Version = c55NewerKube

	if status := s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeInProgress || !strings.Contains(status.Message, "1 of 3 are machines") {
		t.Fatalf("only cp-b has both: %+v", status)
	}
}

// A machine replaced by one with the same host name (a bare metal host provisioned again): the answer of the earlier
// machine, and the pod that gave it, are not taken for the new node.
func TestReplaceDoesNotTakeTheAnswerOfAnEarlierMachineOfTheSameName(t *testing.T) {
	first := c55Node("host-1", "uid-1", c55Kubelet, 0)
	s := newC55Setup(true, first, c55Pod("p-1", "host-1", c55OldImage, 1))
	if status := s.reconcile(t); !strings.Contains(status.Message, "0 of 1 are machines") || strings.Contains(status.Message, "not said") {
		t.Fatalf("the first machine answered: %+v", status)
	}

	// The host is provisioned again from the node image of the release: same name, another Node object.
	s.delete(t, first)
	s.create(t, c55Node("host-1", "uid-2", c55Kubelet, 30))
	if status := s.reconcile(t); !strings.Contains(status.Message, "0 of 1 are machines") || !strings.Contains(status.Message, "1 have not said yet") {
		t.Fatalf("the earlier machine's answer must not count for the new node: %+v", status)
	}

	s.create(t, c55Pod("p-2", "host-1", c55NewImage, 31))
	if status := s.reconcile(t); status.State != lifecyclev1alpha1.UpgradeSucceeded {
		t.Fatalf("the new machine answered with the image of the release: %+v", status)
	}
}

// Without the node probe (no image of the Lifecycle Manager) the nodes can not be asked: kubelet version only, as
// before, and the message says what was compared.
func TestReplaceWithoutTheProbeCountsByKubeletVersion(t *testing.T) {
	s := newC55Setup(false, c55Node("cp-a", "a", c55Kubelet, 0), c55Node("cp-b", "b", "v1.36.0+rke2r1", 0))
	status := s.reconcile(t)
	if status.State != lifecyclev1alpha1.UpgradeInProgress || status.Message != "Upgrade strategy Replace: waiting for nodes to be replaced, 1 of 2 run "+c55Kubelet {
		t.Fatalf("got %+v", status)
	}
	if s.probePlanExists(t) {
		t.Error("nothing is asked without the probe")
	}
}

func TestReplacedNodes(t *testing.T) {
	nodes := []corev1.Node{*c55Node("a", "ua", c55Kubelet, 0), *c55Node("b", "ub", c55Kubelet, 0), *c55Node("c", "uc", c55Kubelet, 0),
		*c55Node("d", "ud", "v1.36.0+rke2r1", 0), *c55Node("e", "ue", c55Kubelet, 0)}
	answers := map[string]nodeprobe.Result{
		"a": {OSImage: c55NewImage, Source: c55Marker, NodeUID: "ua"},
		"b": {OSImage: c55OldImage, Source: c55Marker},
		"c": {Error: "reading etc/elemental/deployment.yaml: no such file"},
		"d": {OSImage: c55NewImage, Source: c55Marker},
		"e": {OSImage: c55NewImage, Source: "deployment", NodeUID: "another"},
	}
	if got := reconcilers.ReplacedNodes(nodes, answers, c55Kubelet, c55NewImage); strings.Join(got, ",") != "a" {
		t.Errorf("by kubelet and image: %v (want a: b runs the old image, c did not say, d runs another kubelet, e answered as another node)", got)
	}
	if got := reconcilers.ReplacedNodes(nodes, nil, c55Kubelet, ""); strings.Join(got, ",") != "a,b,c,e" {
		t.Errorf("without an image to compare, the kubelet alone: %v", got)
	}
}
