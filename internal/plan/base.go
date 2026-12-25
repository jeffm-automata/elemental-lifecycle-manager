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

package plan

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
)

const (
	// Namespace for the SUC Plans.
	Namespace = "cattle-system"

	// ControlPlaneLabel is an identifier of control plane nodes.
	ControlPlaneLabel = "node-role.kubernetes.io/control-plane"

	// hostnameLabel is a label that every node of a cluster has.
	hostnameLabel = "kubernetes.io/hostname"

	// drainTimeout is the time a node is given to evict its workloads.
	drainTimeout = 15 * time.Minute
)

// workerConcurrency returns the number of worker nodes a Plan upgrades at the same time.
// Worker nodes are upgraded one at a time unless a higher concurrency is requested.
func workerConcurrency(concurrency int64) int64 {
	return max(concurrency, 1)
}

// basePlan returns the parts of a SUC Plan that are common to all upgrade plans.
//
// The job deadline is the time, in seconds, that SUC gives a single upgrade job. A job covers everything
// that happens on a node: pulling the images, the drain, the upgrade itself, a reboot or restart of the node
// and the pod that confirms the result afterwards. SUC falls back to a controller wide default when a Plan
// does not set a deadline (900 seconds as deployed by its chart), and a job that exceeds it is failed and
// not started again.
func basePlan(name string, drain bool, jobDeadline time.Duration) *upgradecattlev1.Plan {
	const (
		kind               = "Plan"
		apiVersion         = "upgrade.cattle.io/v1"
		serviceAccountName = "system-upgrade-controller"
	)

	plan := &upgradecattlev1.Plan{
		TypeMeta: metav1.TypeMeta{
			Kind:       kind,
			APIVersion: apiVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: Namespace,
		},
		Spec: upgradecattlev1.PlanSpec{
			ServiceAccountName:    serviceAccountName,
			JobActiveDeadlineSecs: new(int64(jobDeadline.Seconds())),
		},
	}

	if drain {
		timeout := intstr.FromString(drainTimeoutString())
		deleteEmptyDirData := true
		ignoreDaemonSets := true
		plan.Spec.Drain = &upgradecattlev1.DrainSpec{
			Timeout:            &timeout,
			DeleteEmptydirData: &deleteEmptyDirData,
			IgnoreDaemonSets:   &ignoreDaemonSets,
			Force:              true,
		}
	} else {
		// By default when drain is enabled, cordon is enabled as well,
		// so if drain is disabled we need to ensure the node is cordoned.
		plan.Spec.Cordon = true
	}

	return plan
}

// drainTimeoutString returns the drain timeout in the form that SUC expects, e.g. "15m".
func drainTimeoutString() string {
	return fmt.Sprintf("%dm", int(drainTimeout.Minutes()))
}

// RetryRequestAnnotation records on a SUC Plan the retry request of the Release (lifecyclev1alpha1.RetryRequestedAnnotation)
// that the Plan has seen. A request that differs from it starts the retries of a Plan that was given up again.
const RetryRequestAnnotation = "lifecycle.suse.com/retry-request"

// Rollout holds what the Release says about how nodes are taken out of service for an upgrade, beyond
// what the plan builders take as arguments.
type Rollout struct {
	// DrainTimeout replaces the default time a node is given to evict its workloads. Zero keeps the default.
	DrainTimeout time.Duration
	// ControlPlaneConcurrency is the number of control plane nodes that are upgraded at the same time.
	// Values below 2 keep the default of one node at a time.
	ControlPlaneConcurrency int64
	// RetryRequest is the retry request of the Release, recorded on the Plan.
	RetryRequest string
	// Handoff selects the pods that are evicted from a node that is cordoned and not drained, before its upgrade
	// job reboots or restarts it (see AgentHandoff). Nil: such a node is only cordoned.
	Handoff *metav1.LabelSelector
	// HandoffTimeout bounds the evictions of Handoff. Zero means DefaultHandoffTimeout.
	HandoffTimeout time.Duration
}

// Apply sets the rollout options on a plan that one of the builders of this package has returned.
// controlPlane says whether the plan is one for control plane nodes.
//
// The deadline of the upgrade job covers the drain, so it moves with the drain timeout.
func (r Rollout) Apply(p *upgradecattlev1.Plan, controlPlane bool) {
	if p.Spec.Drain != nil && r.DrainTimeout > 0 && r.DrainTimeout != drainTimeout {
		timeout := intstr.FromString(fmt.Sprintf("%ds", int64(r.DrainTimeout.Seconds())))
		p.Spec.Drain.Timeout = &timeout

		if p.Spec.JobActiveDeadlineSecs != nil {
			deadline := *p.Spec.JobActiveDeadlineSecs + int64((r.DrainTimeout - drainTimeout).Seconds())
			p.Spec.JobActiveDeadlineSecs = &deadline
		}
	}

	if controlPlane && r.ControlPlaneConcurrency > 1 {
		p.Spec.Concurrency = r.ControlPlaneConcurrency
	}

	if r.Handoff != nil && p.Spec.Drain == nil && p.Spec.Cordon {
		agentHandoff(p, r.Handoff, r.HandoffTimeout)
	}

	if r.RetryRequest != "" {
		if p.Annotations == nil {
			p.Annotations = map[string]string{}
		}
		p.Annotations[RetryRequestAnnotation] = r.RetryRequest
	}
}

// MaxControlPlaneConcurrency returns how many of the given number of control plane nodes can be away at the same
// time without etcd losing its quorum, and never less than one: a cluster with one or two control plane nodes
// loses its API for the time of an upgrade whatever the setting.
func MaxControlPlaneConcurrency(controlPlaneNodes int) int64 {
	return int64(max((controlPlaneNodes-1)/2, 1))
}
