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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	agentNamespace = "cattle-system"
	agentName      = "cattle-cluster-agent"
	spreadCP1      = "cp1"
	spreadCP2      = "cp2"
	spreadCP3      = "cp3"
	spreadWorker   = "worker1"
	appLabel       = "app"
	firstPlanName  = "first"
	labelTrue      = "true"
)

var agentKey = types.NamespacedName{Namespace: agentNamespace, Name: agentName}

// newAgentDeployment returns a Deployment like the one Rancher deploys: settled, with the given number of replicas.
func newAgentDeployment(namespace, name string, replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appLabel: name}},
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key: "kubernetes.io/os", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"windows"},
							}},
						}}},
					}},
					Tolerations: []corev1.Toleration{{
						Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
					}},
				},
			},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: replicas},
	}
}

// newAgentPod returns a pod of the Deployment on the given node, created at the given time.
func newAgentPod(namespace, app, name, node string, created time.Time, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, Labels: map[string]string{appLabel: app},
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
		},
	}
}

var _ = Describe("Spreader settings", func() {
	It("reads the Deployments to spread", func() {
		Expect(reconcilers.ParseSpreadDeployments("")).To(Equal([]types.NamespacedName{agentKey}))
		Expect(reconcilers.ParseSpreadDeployments(" none ")).To(BeEmpty())
		Expect(reconcilers.ParseSpreadDeployments("a/b, c/d,")).To(Equal([]types.NamespacedName{
			{Namespace: "a", Name: "b"}, {Namespace: "c", Name: "d"},
		}))
		for _, bad := range []string{"b", "a/", "/b", "a/b/c"} {
			_, err := reconcilers.ParseSpreadDeployments(bad)
			Expect(err).To(HaveOccurred(), bad)
		}
	})

	It("reads the wait", func() {
		Expect(reconcilers.ParseSpreadWait("")).To(Equal(reconcilers.DefaultSpreadWait))
		Expect(reconcilers.ParseSpreadWait("0")).To(BeZero())
		Expect(reconcilers.ParseSpreadWait("90s")).To(Equal(90 * time.Second))
		for _, bad := range []string{"-1m", "three"} {
			_, err := reconcilers.ParseSpreadWait(bad)
			Expect(err).To(HaveOccurred(), bad)
		}
	})
})

var _ = Describe("Spreader", func() {
	var (
		ctx        context.Context
		fakeClient client.Client
		spreader   *reconcilers.Spreader
		now        time.Time
		created    time.Time
	)

	podNames := func() []string {
		pods := &corev1.PodList{}
		Expect(fakeClient.List(ctx, pods, client.InNamespace(agentNamespace))).To(Succeed())
		names := make([]string, 0, len(pods.Items))
		for _, pod := range pods.Items {
			names = append(names, pod.Name+"@"+pod.Spec.NodeName)
		}
		return names
	}

	updateNode := func(name string, mutate func(node *corev1.Node)) {
		node := &corev1.Node{}
		Expect(fakeClient.Get(ctx, client.ObjectKey{Name: name}, node)).To(Succeed())
		mutate(node)
		Expect(fakeClient.Update(ctx, node)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		now = time.Date(2026, 12, 20, 2, 30, 0, 0, time.UTC)
		created = time.Date(2026, 12, 20, 2, 11, 18, 0, time.UTC)
		spreader = &reconcilers.Spreader{
			Client:      fakeClient,
			Deployments: []types.NamespacedName{agentKey},
			Wait:        3 * time.Minute,
			Now:         func() time.Time { return now },
		}
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true))).To(Succeed())
		}
		Expect(fakeClient.Create(ctx, testutil.NewTestNode(spreadWorker, false))).To(Succeed())
	})

	Context("on a cluster without the Deployment (no Rancher)", func() {
		It("does nothing and waits for nothing", func() {
			Expect(spreader.Spread(ctx)).To(BeEmpty())

			first := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: firstPlanName}}
			Expect(spreader.HoldFirstPlan(ctx, first)).To(BeNil())
		})
	})

	Context("with the Deployment of L25: both ready replicas on one node", func() {
		BeforeEach(func() {
			Expect(fakeClient.Create(ctx, newAgentDeployment(agentNamespace, agentName, 2))).To(Succeed())
			Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-56pn2", spreadCP1, created, true))).To(Succeed())
			Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-sr8bn", spreadCP1, created.Add(7*time.Minute), true))).To(Succeed())
		})

		It("evicts the newest of them and keeps the oldest", func() {
			waiting := spreader.Spread(ctx)
			Expect(waiting).To(ConsistOf(ContainSubstring("moving pod agent-sr8bn off node cp1")))
			Expect(podNames()).To(ConsistOf("agent-56pn2@cp1"))
		})

		It("waits while the replacement starts, and is done once it runs on another node", func() {
			spreader.Spread(ctx)
			replacement := newAgentPod(agentNamespace, agentName, "agent-c6d4t", "", now, false)
			Expect(fakeClient.Create(ctx, replacement)).To(Succeed())
			Expect(spreader.Spread(ctx)).To(ConsistOf(ContainSubstring("1 pod(s) starting or stopping")))

			Expect(fakeClient.Delete(ctx, replacement)).To(Succeed())
			Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-c6d4t", spreadCP2, now, true))).To(Succeed())
			Expect(spreader.Spread(ctx)).To(BeEmpty())
			Expect(podNames()).To(ConsistOf("agent-56pn2@cp1", "agent-c6d4t@cp2"))
		})

		It("moves again only after the interval when the replacement lands on the same node, and gives up after three moves", func() {
			for move := 1; move <= 3; move++ {
				Expect(spreader.Spread(ctx)).To(ConsistOf(ContainSubstring("moving pod")), "move %d", move)
				Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-again", spreadCP1, now.Add(time.Second), true))).To(Succeed())

				now = now.Add(30 * time.Second)
				if move < 3 {
					Expect(spreader.Spread(ctx)).To(ConsistOf(ContainSubstring("all 2 ready replicas on node cp1")), "move %d", move)
				} else {
					// Three moves did not spread them: left alone, not waited for.
					Expect(spreader.Spread(ctx)).To(BeEmpty())
				}
				Expect(podNames()).To(HaveLen(2))
				now = now.Add(31 * time.Second)
			}
			Expect(spreader.Spread(ctx)).To(BeEmpty())
			Expect(podNames()).To(ConsistOf("agent-56pn2@cp1", "agent-again@cp1"))
		})

		It("does nothing when no other node could take a replica", func() {
			updateNode(spreadCP2, func(node *corev1.Node) { node.Spec.Unschedulable = true })
			notReady := &corev1.Node{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: spreadCP3}, notReady)).To(Succeed())
			notReady.Status.Conditions[0].Status = corev1.ConditionFalse
			Expect(fakeClient.Status().Update(ctx, notReady)).To(Succeed())
			updateNode(spreadWorker, func(node *corev1.Node) {
				node.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
			})
			Expect(spreader.Spread(ctx)).To(BeEmpty())
			Expect(podNames()).To(HaveLen(2))

			// The same worker, labelled as a node the pods may not run on, does not count either.
			updateNode(spreadWorker, func(node *corev1.Node) {
				node.Spec.Taints = nil
				node.Labels = map[string]string{"kubernetes.io/os": "windows"}
			})
			Expect(spreader.Spread(ctx)).To(BeEmpty())
			Expect(podNames()).To(HaveLen(2))
		})

		It("counts a tainted node whose taint the pods tolerate", func() {
			for _, name := range []string{spreadCP2, spreadCP3} {
				updateNode(name, func(node *corev1.Node) {
					node.Spec.Taints = []corev1.Taint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}
				})
			}
			updateNode(spreadWorker, func(node *corev1.Node) { node.Spec.Unschedulable = true })
			Expect(spreader.Spread(ctx)).To(ConsistOf(ContainSubstring("moving pod")))
			Expect(podNames()).To(HaveLen(1))
		})

		It("waits without evicting while the Deployment rolls out", func() {
			deployment := &appsv1.Deployment{}
			Expect(fakeClient.Get(ctx, agentKey, deployment)).To(Succeed())
			deployment.Status.UpdatedReplicas = 1
			Expect(fakeClient.Status().Update(ctx, deployment)).To(Succeed())

			Expect(spreader.Spread(ctx)).To(ConsistOf(ContainSubstring("rolling out")))
			Expect(podNames()).To(HaveLen(2))
		})

		It("reports a refused eviction (a PodDisruptionBudget) as waiting, not as an error", func() {
			refusing := fake.NewClientBuilder().WithScheme(testutil.NewTestScheme()).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(_ context.Context, _ client.Client, subResource string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
						Expect(subResource).To(Equal("eviction"))
						return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 10)
					},
				}).Build()
			for _, name := range []string{spreadCP1, spreadCP2} {
				Expect(refusing.Create(ctx, testutil.NewTestNode(name, true))).To(Succeed())
			}
			Expect(refusing.Create(ctx, newAgentDeployment(agentNamespace, agentName, 2))).To(Succeed())
			Expect(refusing.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-a", spreadCP1, created, true))).To(Succeed())
			Expect(refusing.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-b", spreadCP1, created, true))).To(Succeed())
			spreader.Client = refusing

			Expect(spreader.Spread(ctx)).To(ConsistOf(ContainSubstring("all 2 ready replicas on node cp1")))
		})

		It("holds the first plan while moving, releases it when spread, and holds no plan that exists", func() {
			first := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: firstPlanName}}
			status, err := spreader.HoldFirstPlan(ctx, first)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(lifecyclev1alpha1.UpgradeInProgress))
			Expect(status.Message).To(Equal("Waiting for replicas to run on more than one node before the first node is upgraded " +
				"(at most 3m0s more): cattle-system/cattle-cluster-agent: moving pod agent-sr8bn off node cp1"))

			Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-c6d4t", spreadCP3, now, true))).To(Succeed())
			now = now.Add(20 * time.Second)
			Expect(spreader.HoldFirstPlan(ctx, first)).To(BeNil())

			Expect(fakeClient.Create(ctx, testutil.NewTestSUCPlan(firstPlanName, plan.Namespace))).To(Succeed())
			Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-late", spreadCP1, now, false))).To(Succeed())
			Expect(spreader.HoldFirstPlan(ctx, first)).To(BeNil())
		})

		It("stops holding when the wait is over, and does not hold at all with a wait of zero", func() {
			first := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: firstPlanName}}
			Expect(spreader.HoldFirstPlan(ctx, first)).NotTo(BeNil())
			Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-c6d4t", "", now, false))).To(Succeed())

			now = now.Add(2 * time.Minute)
			status, err := spreader.HoldFirstPlan(ctx, first)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Message).To(ContainSubstring("(at most 1m0s more)"))

			now = now.Add(time.Minute)
			Expect(spreader.HoldFirstPlan(ctx, first)).To(BeNil())

			spreader.Wait = 0
			other := &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: "other"}}
			Expect(spreader.HoldFirstPlan(ctx, other)).To(BeNil())
		})
	})

	It("leaves a Deployment with one replica, or replicas on two nodes, alone", func() {
		Expect(fakeClient.Create(ctx, newAgentDeployment(agentNamespace, agentName, 1))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-a", spreadCP1, created, true))).To(Succeed())
		Expect(spreader.Spread(ctx)).To(BeEmpty())

		Expect(fakeClient.Create(ctx, newAgentDeployment("other", "web", 2))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod("other", "web", "web-a", spreadCP1, created, true))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod("other", "web", "web-b", spreadWorker, created, true))).To(Succeed())
		spreader.Deployments = append(spreader.Deployments, types.NamespacedName{Namespace: "other", Name: "web"})
		Expect(spreader.Spread(ctx)).To(BeEmpty())
		Expect(podNames()).To(HaveLen(1))
	})

	It("handles a Deployment that carries the label, also when it is not in the list", func() {
		spreader.Deployments = nil
		deployment := newAgentDeployment("apps", "api", 3)
		deployment.Labels = map[string]string{reconcilers.SpreadLabel: labelTrue}
		Expect(fakeClient.Create(ctx, deployment)).To(Succeed())
		for i, name := range []string{"api-a", "api-b", "api-c"} {
			Expect(fakeClient.Create(ctx, newAgentPod("apps", "api", name, spreadWorker, created.Add(time.Duration(i)*time.Minute), true))).To(Succeed())
		}

		Expect(spreader.Spread(ctx)).To(ConsistOf("apps/api: moving pod api-c off node worker1"))
		pods := &corev1.PodList{}
		Expect(fakeClient.List(ctx, pods, client.InNamespace("apps"))).To(Succeed())
		Expect(pods.Items).To(HaveLen(2))
	})

	It("does nothing when it is nil", func() {
		var none *reconcilers.Spreader
		Expect(none.Spread(ctx)).To(BeNil())
		Expect(none.HoldFirstPlan(ctx, &upgradecattlev1.Plan{})).To(BeNil())
	})

	It("reports an error reading the plan, other than not found", func() {
		failing := fake.NewClientBuilder().WithScheme(testutil.NewTestScheme()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isPlan := obj.(*upgradecattlev1.Plan); isPlan {
						return apierrors.NewServiceUnavailable("etcd is busy")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		spreader.Client = failing
		_, err := spreader.HoldFirstPlan(ctx, &upgradecattlev1.Plan{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: firstPlanName}})
		Expect(err).To(MatchError(ContainSubstring("etcd is busy")))
	})
})

var _ = Describe("OS and Kubernetes phases with a Spreader", func() {
	var (
		ctx         context.Context
		fakeClient  client.Client
		mockPlanRec *testutil.MockPlanReconciler
		spreader    *reconcilers.Spreader
		created     []string
	)

	BeforeEach(func() {
		ctx = context.Background()
		fakeClient = testutil.NewFakeClient(testutil.NewTestScheme())
		mockPlanRec = testutil.NewMockPlanReconciler()
		created = nil
		mockPlanRec.ReconcileFn = func(_ context.Context, desired *upgradecattlev1.Plan) (*reconcilers.PlanResult, error) {
			created = append(created, desired.Name)
			return &reconcilers.PlanResult{Status: &upgrade.PhaseStatus{State: lifecyclev1alpha1.UpgradeInProgress, Message: desired.Name}}, nil
		}
		now := time.Date(2026, 12, 20, 2, 30, 0, 0, time.UTC)
		spreader = &reconcilers.Spreader{
			Client: fakeClient, Deployments: []types.NamespacedName{agentKey}, Wait: 3 * time.Minute,
			Now: func() time.Time { return now },
		}
		for _, name := range []string{spreadCP1, spreadCP2, spreadCP3} {
			Expect(fakeClient.Create(ctx, testutil.NewTestNode(name, true, testutil.WithVersion(testOldK8sVersion)))).To(Succeed())
		}
	})

	colocate := func() {
		at := time.Date(2026, 12, 20, 2, 11, 18, 0, time.UTC)
		Expect(fakeClient.Create(ctx, newAgentDeployment(agentNamespace, agentName, 2))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-a", spreadCP1, at, true))).To(Succeed())
		Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-b", spreadCP1, at.Add(time.Minute), true))).To(Succeed())
	}

	It("OS: holds the first plan while a replica moves, then creates it", func() {
		colocate()
		reconciler := reconcilers.NewOSReconciler(fakeClient, mockPlanRec)
		reconciler.Spread = spreader
		config := testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:v1.0.0", "v1.0.0"))

		status, err := reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(created).To(BeEmpty())
		Expect(status.Message).To(ContainSubstring("moving pod agent-b off node cp1"))

		Expect(fakeClient.Create(ctx, newAgentPod(agentNamespace, agentName, "agent-c", spreadCP2, time.Now(), true))).To(Succeed())
		_, err = reconciler.Reconcile(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		Expect(created).NotTo(BeEmpty())
	})

	It("OS: creates the plans as before on a cluster without the Deployment", func() {
		reconciler := reconcilers.NewOSReconciler(fakeClient, mockPlanRec)
		reconciler.Spread = spreader
		_, err := reconciler.Reconcile(ctx, testutil.NewTestConfig(testutil.WithOS("registry.example.com/os:v1.0.0", "v1.0.0")))
		Expect(err).NotTo(HaveOccurred())
		Expect(created).NotTo(BeEmpty())
	})

	It("Kubernetes: holds the first plan while a replica moves", func() {
		colocate()
		reconciler := reconcilers.NewKubernetesReconciler(fakeClient, mockPlanRec, testutil.NewMockPackagedComponentsHandler())
		reconciler.Spread = spreader
		status, err := reconciler.Reconcile(ctx, testutil.NewTestConfig(testutil.WithKubernetes("registry.example.com/k8s:v1.30.0", testK8sVersion)))
		Expect(err).NotTo(HaveOccurred())
		Expect(created).To(BeEmpty())
		Expect(status.Message).To(ContainSubstring("Waiting for replicas to run on more than one node"))
	})
})
