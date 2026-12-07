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
	"testing"
	"time"
)

func TestRolloutAppliesDrainTimeoutConcurrencyAndRetryRequest(t *testing.T) {
	cp := KubernetesControlPlane("platform", "1.2.0", "v1.37.2+rke2r1", true)
	wk := KubernetesWorker("platform", "1.2.0", "v1.37.2+rke2r1", true, 2)
	cpDeadline, wkDeadline := *cp.Spec.JobActiveDeadlineSecs, *wk.Spec.JobActiveDeadlineSecs

	r := Rollout{DrainTimeout: 5 * time.Minute, ControlPlaneConcurrency: 2, RetryRequest: "2026-12-07T05:00:00Z"}
	r.Apply(cp, true)
	r.Apply(wk, false)

	for name, p := range map[string]*struct {
		timeout  string
		deadline int64
		was      int64
	}{
		"control plane": {cp.Spec.Drain.Timeout.String(), *cp.Spec.JobActiveDeadlineSecs, cpDeadline},
		"worker":        {wk.Spec.Drain.Timeout.String(), *wk.Spec.JobActiveDeadlineSecs, wkDeadline},
	} {
		if p.timeout != "300s" {
			t.Errorf("%s: drain timeout %s, want 300s", name, p.timeout)
		}
		// The job deadline covers the drain: ten minutes less drain, ten minutes less deadline.
		if p.deadline != p.was-600 {
			t.Errorf("%s: job deadline %d, was %d", name, p.deadline, p.was)
		}
	}

	if cp.Spec.Concurrency != 2 {
		t.Errorf("control plane concurrency %d, want 2", cp.Spec.Concurrency)
	}
	if wk.Spec.Concurrency != 2 {
		t.Errorf("the worker concurrency is not the control plane's to change: %d", wk.Spec.Concurrency)
	}
	if cp.Annotations[RetryRequestAnnotation] != "2026-12-07T05:00:00Z" || wk.Annotations[RetryRequestAnnotation] != "2026-12-07T05:00:00Z" {
		t.Errorf("retry request not recorded: %v %v", cp.Annotations, wk.Annotations)
	}
}

func TestRolloutLeavesDefaultsAndUndrainedPlansAlone(t *testing.T) {
	drained := KubernetesControlPlane("platform", "1.2.0", "v1.37.2+rke2r1", true)
	timeout, deadline := drained.Spec.Drain.Timeout.String(), *drained.Spec.JobActiveDeadlineSecs

	Rollout{}.Apply(drained, true)
	if drained.Spec.Drain.Timeout.String() != timeout || *drained.Spec.JobActiveDeadlineSecs != deadline || drained.Spec.Concurrency != 1 || drained.Annotations != nil {
		t.Errorf("an empty rollout changed the plan: %+v", drained.Spec)
	}

	// Drain is off: the node is cordoned only, there is no drain to give a timeout to.
	cordoned := KubernetesWorker("platform", "1.2.0", "v1.37.2+rke2r1", false, 1)
	deadline = *cordoned.Spec.JobActiveDeadlineSecs
	Rollout{DrainTimeout: time.Hour, ControlPlaneConcurrency: 3}.Apply(cordoned, false)
	if cordoned.Spec.Drain != nil || !cordoned.Spec.Cordon || *cordoned.Spec.JobActiveDeadlineSecs != deadline || cordoned.Spec.Concurrency != 1 {
		t.Errorf("a plan without drain was changed: %+v", cordoned.Spec)
	}
}

func TestMaxControlPlaneConcurrencyKeepsTheEtcdQuorum(t *testing.T) {
	for nodes, want := range map[int]int64{0: 1, 1: 1, 2: 1, 3: 1, 4: 1, 5: 2, 6: 2, 7: 3} {
		if got := MaxControlPlaneConcurrency(nodes); got != want {
			t.Errorf("%d control plane nodes: %d at a time, want %d", nodes, got, want)
		}
	}
}
