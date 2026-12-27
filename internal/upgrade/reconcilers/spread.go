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

package reconcilers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
)

// SpreadLabel marks a Deployment whose ready replicas should not all run on one node while nodes are upgraded, in
// addition to the Deployments named in Spreader.Deployments. Value "true".
const SpreadLabel = "lifecycle.suse.com/spread-replicas"

// DefaultSpreadDeployments is the list used when ELEMENTAL_SPREAD_DEPLOYMENTS is not set: the cluster agent that
// Rancher deploys on the clusters it manages. On a cluster without Rancher the Deployment does not exist and nothing
// is done. In lab run L25 (3 + 1 bare metal nodes) both of its replicas ran on the node that was drained third, were
// stopped together, and Rancher showed the cluster "unavailable" for 41 s.
var DefaultSpreadDeployments = []types.NamespacedName{{Namespace: "cattle-system", Name: "cattle-cluster-agent"}}

// DefaultSpreadWait is the longest time the first upgrade plan of a phase is held back while one replica of a
// Deployment is moved to another node.
const DefaultSpreadWait = 3 * time.Minute

// DefaultSpreadInterval is the shortest time between two moves of a replica of the same Deployment.
const DefaultSpreadInterval = time.Minute

// spreadMaxMoves is the number of moves in a row after which a Deployment whose replicas keep coming back to one
// node is left alone: the scheduler is then not able, or not willing, to place them apart.
const spreadMaxMoves = 3

// ParseSpreadDeployments reads ELEMENTAL_SPREAD_DEPLOYMENTS: empty means DefaultSpreadDeployments, "none" an empty
// list, anything else a comma separated list of namespace/name.
func ParseSpreadDeployments(value string) ([]types.NamespacedName, error) {
	value = strings.TrimSpace(value)
	switch value {
	case "":
		return slices.Clone(DefaultSpreadDeployments), nil
	case "none":
		return nil, nil
	}

	var result []types.NamespacedName
	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		namespace, name, ok := strings.Cut(item, "/")
		if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("a Deployment to spread must be given as namespace/name, not %q", item)
		}
		result = append(result, types.NamespacedName{Namespace: namespace, Name: name})
	}
	return result, nil
}

// ParseSpreadWait reads ELEMENTAL_SPREAD_WAIT: empty means DefaultSpreadWait, 0 does not hold the first plan back
// (replicas are still moved), anything else must be a positive Go duration.
func ParseSpreadWait(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultSpreadWait, nil
	}
	if value == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("the spread wait must be 0 or a positive duration such as 3m, not %q", value)
	}
	return d, nil
}

// Spreader keeps the ready replicas of some Deployments from all running on one node while the nodes are upgraded
// one after the other.
//
// The system-upgrade-controller drains (or only cordons) a node and then reboots it. When every ready replica of a
// Deployment runs on that node, the Deployment has none for as long as its new pods take to start somewhere else.
// The scheduler does not prevent this: a preferred pod anti-affinity only counts when a pod is placed, and pods that
// were placed while a single node was schedulable (a cluster that grows from one node) stay where they are.
//
// So, while a phase that visits the nodes runs, the Spreader looks at each Deployment it is given. When the
// Deployment wants two replicas or more, has no pod that is starting or stopping, and all of its ready pods run on
// one node while another node could take one of them, it evicts the newest of those pods. The Deployment creates a
// replacement and the scheduler, which now sees the other pod on that node, places it elsewhere. The oldest pod is
// kept on purpose: it is the one with the longest standing connections (for the Rancher cluster agent, the session
// that Rancher checks the cluster through).
//
// The eviction API is used, so a PodDisruptionBudget is respected. Nothing is done for a Deployment that does not
// exist, which keeps the Spreader inert on clusters without the software it is configured for. Errors are logged and
// never fail the upgrade.
type Spreader struct {
	// Client reads Deployments and Nodes and creates evictions.
	Client client.Client
	// PodReader lists pods. Nil means Client.
	PodReader client.Reader
	// Deployments are the Deployments to look at, besides those that carry SpreadLabel.
	Deployments []types.NamespacedName
	// Wait is how long the first plan of a phase is held back, at most, while replicas are moved. Zero: not held.
	Wait time.Duration
	// Interval is the shortest time between two moves for the same Deployment. Zero means DefaultSpreadInterval.
	Interval time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time

	mu        sync.Mutex
	lastMove  map[types.NamespacedName]time.Time
	moves     map[types.NamespacedName]int
	holdSince map[string]time.Time
	// stepMoves and stepLastMove count the moves of GuardStep, apart from those of Spread.
	stepMoves    map[types.NamespacedName]int
	stepLastMove map[types.NamespacedName]time.Time
}

func (s *Spreader) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Spreader) podReader() client.Reader {
	if s.PodReader != nil {
		return s.PodReader
	}
	return s.Client
}

// HoldFirstPlan moves replicas where needed (see Spread) and returns the status to report instead of creating the
// given first plan of a phase while a move is under way, or nil when the plan exists already, there is nothing to
// wait for, or Wait has passed. A nil Spreader does nothing.
func (s *Spreader) HoldFirstPlan(ctx context.Context, first *upgradecattlev1.Plan) (*upgrade.PhaseStatus, error) {
	if s == nil || first == nil {
		return nil, nil
	}

	waiting := s.Spread(ctx)

	err := s.Client.Get(ctx, client.ObjectKeyFromObject(first), &upgradecattlev1.Plan{})
	if err == nil {
		// The plan runs already: moves can still be made, but nothing is held back any more.
		return nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("retrieving plan %q: %w", first.Name, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holdSince == nil {
		s.holdSince = map[string]time.Time{}
	}
	if len(waiting) == 0 || s.Wait <= 0 {
		delete(s.holdSince, first.Name)
		return nil, nil
	}

	since, ok := s.holdSince[first.Name]
	if !ok {
		since = s.now()
		s.holdSince[first.Name] = since
	}
	left := s.Wait - s.now().Sub(since)
	if left <= 0 {
		log.FromContext(ctx).Info("Replicas are still not spread over the nodes; upgrading anyway",
			"plan", first.Name, "waited", s.Wait.String(), "deployments", waiting)
		return nil, nil
	}

	return &upgrade.PhaseStatus{
		State: lifecyclev1alpha1.UpgradeInProgress,
		Message: fmt.Sprintf("Waiting for replicas to run on more than one node before the first node is upgraded (at most %s more): %s",
			left.Round(time.Second), strings.Join(waiting, "; ")),
	}, nil
}

// Spread looks at every Deployment of the Spreader once, evicts one pod of each Deployment whose ready replicas all
// run on one node (within the limits described on Spreader), and returns a description of each Deployment that is
// not spread yet but may become so: one with a move under way, or one that is about to be moved.
func (s *Spreader) Spread(ctx context.Context) []string {
	if s == nil {
		return nil
	}
	logger := log.FromContext(ctx)

	targets := slices.Clone(s.Deployments)
	labelled := &appsv1.DeploymentList{}
	if err := s.Client.List(ctx, labelled, client.MatchingLabels{SpreadLabel: "true"}); err != nil {
		logger.Info("Could not list the Deployments labelled to be spread over the nodes", "label", SpreadLabel, "error", err.Error())
	} else {
		for i := range labelled.Items {
			key := client.ObjectKeyFromObject(&labelled.Items[i])
			if !slices.Contains(targets, key) {
				targets = append(targets, key)
			}
		}
	}
	if len(targets) == 0 {
		return nil
	}

	nodes := &corev1.NodeList{}
	if err := s.Client.List(ctx, nodes); err != nil {
		logger.Info("Could not list the nodes; replicas are not spread", "error", err.Error())
		return nil
	}

	var waiting []string
	for _, key := range targets {
		if description := s.spreadOne(ctx, key, nodes.Items); description != "" {
			waiting = append(waiting, description)
		}
	}
	return waiting
}

// spreadOne handles one Deployment. It returns a description when the Deployment is waited for, or "".
func (s *Spreader) spreadOne(ctx context.Context, key types.NamespacedName, nodes []corev1.Node) string {
	logger := log.FromContext(ctx).WithValues("deployment", key.String())

	deployment := &appsv1.Deployment{}
	if err := s.Client.Get(ctx, key, deployment); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Info("Could not read the Deployment; its replicas are not spread", "error", err.Error())
		}
		return ""
	}

	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	if replicas < 2 || deployment.DeletionTimestamp != nil {
		return ""
	}
	if deployment.Status.ObservedGeneration < deployment.Generation ||
		deployment.Status.UpdatedReplicas != replicas || deployment.Status.Replicas != replicas {
		// A rollout or a change of scale is under way: whatever is moved now may be replaced anyway.
		return fmt.Sprintf("%s: rolling out", key)
	}

	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil || selector.Empty() {
		return ""
	}
	pods := &corev1.PodList{}
	if err := s.podReader().List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		logger.Info("Could not list the pods of the Deployment; its replicas are not spread", "error", err.Error())
		return ""
	}

	ready, unsettled := classifyPods(pods.Items)
	if unsettled > 0 {
		// A replica is starting or stopping, maybe after a move: look again when it has settled.
		return fmt.Sprintf("%s: %d pod(s) starting or stopping", key, unsettled)
	}

	nodeName := sameNode(ready)
	if len(ready) < 2 || nodeName == "" {
		s.settled(key)
		return ""
	}

	if !anotherNodeFits(nodes, nodeName, &deployment.Spec.Template.Spec) {
		// A single schedulable node, or none that the pods may run on: nothing can be spread.
		return ""
	}

	colocated := fmt.Sprintf("%s: all %d ready replicas on node %s", key, len(ready), nodeName)
	switch s.mayMove(key) {
	case moveGivenUp:
		return ""
	case moveTooSoon:
		return colocated
	}

	newest := newestPod(ready)
	eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: newest.Namespace, Name: newest.Name}}
	if err := s.Client.SubResource("eviction").Create(ctx, newest, eviction); err != nil {
		if apierrors.IsNotFound(err) {
			return ""
		}
		// A PodDisruptionBudget that allows no disruption now answers 429; anything else is logged the same way.
		logger.Info("Could not evict a pod to spread the replicas over the nodes", "pod", newest.Name, "node", nodeName, "error", err.Error())
		return colocated
	}

	s.mu.Lock()
	s.lastMove[key] = s.now()
	s.moves[key]++
	s.mu.Unlock()
	logger.Info("Moved one replica to another node, so that upgrading one node does not stop all of them",
		"pod", newest.Name, "node", nodeName, "readyReplicas", len(ready))
	return fmt.Sprintf("%s: moving pod %s off node %s", key, newest.Name, nodeName)
}

type moveDecision int

const (
	moveAllowed moveDecision = iota
	moveTooSoon
	moveGivenUp
)

// mayMove says whether a replica of the Deployment may be moved now (see Spreader.Interval and spreadMaxMoves).
func (s *Spreader) mayMove(key types.NamespacedName) moveDecision {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastMove == nil {
		s.lastMove = map[types.NamespacedName]time.Time{}
		s.moves = map[types.NamespacedName]int{}
	}
	if s.moves[key] >= spreadMaxMoves {
		return moveGivenUp
	}
	interval := s.Interval
	if interval <= 0 {
		interval = DefaultSpreadInterval
	}
	if last, ok := s.lastMove[key]; ok && s.now().Sub(last) < interval {
		return moveTooSoon
	}
	return moveAllowed
}

// classifyPods returns the ready pods that run on a node and are not being deleted, and the number of the others that
// have not ended (starting, not ready, or stopping).
func classifyPods(pods []corev1.Pod) ([]*corev1.Pod, int) {
	var ready []*corev1.Pod
	unsettled := 0
	for i := range pods {
		pod := &pods[i]
		switch {
		case pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed:
			continue
		case pod.DeletionTimestamp == nil && pod.Spec.NodeName != "" && isPodReady(pod):
			ready = append(ready, pod)
		default:
			unsettled++
		}
	}
	return ready, unsettled
}

// newestPod returns the pod created last (by name when two were created in the same second). pods is not empty.
func newestPod(pods []*corev1.Pod) *corev1.Pod {
	newest := pods[0]
	for _, pod := range pods[1:] {
		if pod.CreationTimestamp.After(newest.CreationTimestamp.Time) ||
			(pod.CreationTimestamp.Equal(&newest.CreationTimestamp) && pod.Name > newest.Name) {
			newest = pod
		}
	}
	return newest
}

// settled forgets the moves of a Deployment that is spread.
func (s *Spreader) settled(key types.NamespacedName) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.moves, key)
}

// sameNode returns the node that all the given pods run on, or "" when they run on more than one (or none).
func sameNode(pods []*corev1.Pod) string {
	if len(pods) == 0 {
		return ""
	}
	name := pods[0].Spec.NodeName
	for _, pod := range pods[1:] {
		if pod.Spec.NodeName != name {
			return ""
		}
	}
	return name
}

func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// anotherNodeFits reports whether a node other than the given one is ready, schedulable, carries no taint of effect
// NoSchedule or NoExecute that the pods do not tolerate, and matches their node selector and required node affinity.
// It is a coarse check, not the scheduler: resources and pod affinities are not considered.
func anotherNodeFits(nodes []corev1.Node, except string, spec *corev1.PodSpec) bool {
	for i := range nodes {
		node := &nodes[i]
		if node.Name == except || node.Spec.Unschedulable || !isNodeReady(node) {
			continue
		}
		if tolerates(spec.Tolerations, node.Spec.Taints) && matchesNodeAffinity(spec, node) {
			return true
		}
	}
	return false
}

func tolerates(tolerations []corev1.Toleration, taints []corev1.Taint) bool {
	for i := range taints {
		taint := &taints[i]
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		if !slices.ContainsFunc(tolerations, func(t corev1.Toleration) bool { return toleratesTaint(&t, taint) }) {
			return false
		}
	}
	return true
}

func toleratesTaint(t *corev1.Toleration, taint *corev1.Taint) bool {
	if t.Effect != "" && t.Effect != taint.Effect {
		return false
	}
	if t.Key != "" && t.Key != taint.Key {
		return false
	}
	switch t.Operator {
	case corev1.TolerationOpExists:
		return true
	case "", corev1.TolerationOpEqual:
		return t.Key != "" && t.Value == taint.Value
	default:
		return false
	}
}

func matchesNodeAffinity(spec *corev1.PodSpec, node *corev1.Node) bool {
	nodeLabels := labels.Set(node.Labels)
	if !labels.SelectorFromSet(spec.NodeSelector).Matches(nodeLabels) {
		return false
	}
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil ||
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return true
	}
	// The terms are ORed; the expressions of a term are ANDed.
	return slices.ContainsFunc(terms, func(term corev1.NodeSelectorTerm) bool {
		if len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0 {
			return false
		}
		for _, expression := range term.MatchExpressions {
			requirement, err := labels.NewRequirement(expression.Key, nodeSelectorOperator(expression.Operator), expression.Values)
			if err != nil || !requirement.Matches(nodeLabels) {
				return false
			}
		}
		for _, field := range term.MatchFields {
			if field.Key != metav1.ObjectNameField {
				continue
			}
			requirement, err := labels.NewRequirement(field.Key, nodeSelectorOperator(field.Operator), field.Values)
			if err != nil || !requirement.Matches(labels.Set{metav1.ObjectNameField: node.Name}) {
				return false
			}
		}
		return true
	})
}

func nodeSelectorOperator(op corev1.NodeSelectorOperator) selection.Operator {
	switch op {
	case corev1.NodeSelectorOpIn:
		return selection.In
	case corev1.NodeSelectorOpNotIn:
		return selection.NotIn
	case corev1.NodeSelectorOpExists:
		return selection.Exists
	case corev1.NodeSelectorOpDoesNotExist:
		return selection.DoesNotExist
	case corev1.NodeSelectorOpGt:
		return selection.GreaterThan
	case corev1.NodeSelectorOpLt:
		return selection.LessThan
	default:
		return selection.Operator(op)
	}
}
