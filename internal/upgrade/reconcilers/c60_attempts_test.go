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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
)

// c60Reconciled: the fallback of w1 (c59Cluster) is recorded and its job removed by a first reconcile; then the pods
// given are added (what the removal and later work leave behind) and the plan is reconciled again. It returns the
// attempts the second reconcile reported.
func c60Reconciled(t *testing.T, pods ...*corev1.Pod) []lifecyclev1alpha1.FailedAttempt {
	t.Helper()
	ctx := context.Background()
	s := c59Cluster(t, true)
	if _, err := s.rec.Reconcile(ctx, s.desired); err != nil {
		t.Fatal(err)
	}
	if len(reconcilersFallbackNodes(t, s)) != 1 {
		t.Fatalf("the first reconcile records the fallback of w1")
	}
	s.log.Drain()
	for _, p := range pods {
		if err := s.client.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.rec.Reconcile(ctx, s.desired); err != nil {
		t.Fatal(err)
	}
	return s.log.Drain()
}

func reconcilersFallbackNodes(t *testing.T, s c59Setup) []string {
	t.Helper()
	var nodes []string
	if v := c59LivePlan(t, s.client).Annotations["lifecycle.suse.com/trial-fallbacks"]; v != "" {
		nodes = append(nodes, v)
	}
	return nodes
}

func c60Has(attempts []lifecyclev1alpha1.FailedAttempt, pod, container string, code int32) bool {
	for _, a := range attempts {
		if a.Pod == pod && a.Container == container && (a.ExitCode == nil && code < 0 || a.ExitCode != nil && *a.ExitCode == code) {
			return true
		}
	}
	return false
}

// L56 U2: the Lifecycle Manager removed the job of the worker that fell back; the pod the job had just started was in
// its drain, which ended with exit code 143 when the pod was removed. status.failedAttempts listed it as a second
// failed attempt, and the page "2 attempts of upgrade jobs ended without success". It is the stop, not an attempt.
func TestTheDrainKilledByTheStopOfTheJobIsNotAFailedAttempt(t *testing.T) {
	killed := withCreated(attemptPod("apply-drain-killed", "w1", c59Plan, corev1.PodFailed,
		[]corev1.ContainerStatus{ended("drain", 143, "Error", "", c59At.Add(17*time.Minute+40*time.Second))}, nil), c59At.Add(17*time.Minute+20*time.Second))
	sigkilled := withCreated(attemptPod("apply-cordon-killed", "w1", c59Plan, corev1.PodFailed,
		[]corev1.ContainerStatus{ended("cordon", 137, "Error", "", c59At.Add(17*time.Minute+45*time.Second))}, nil), c59At.Add(17*time.Minute+30*time.Second))

	got := c60Reconciled(t, killed, sigkilled)
	if c60Has(got, "apply-drain-killed", "drain", 143) || c60Has(got, "apply-cordon-killed", "cordon", 137) {
		t.Errorf("a container killed by the removal of the stopped job is not a failed attempt: %+v", got)
	}
	// The refusals of the fallback stay listed, as C58 and C59 chose.
	if !c60Has(got, "apply-fell1", "upgrade", plan.TrialFallbackExitCode) || !c60Has(got, "apply-fell2", "upgrade", plan.TrialFallbackExitCode) {
		t.Errorf("the refusals of the fallback are still attempts: %+v", got)
	}
}

// A pod that is being removed with the job and fails as a whole (no container says why) is the stop too.
func TestAPodRemovedWithTheStoppedJobIsNotAFailedAttempt(t *testing.T) {
	removed := withCreated(attemptPod("apply-removed", "w1", c59Plan, corev1.PodFailed, nil, nil), c59At.Add(17*time.Minute+20*time.Second))
	gone := metav1.NewTime(c59At.Add(17*time.Minute + 50*time.Second))
	removed.DeletionTimestamp, removed.Finalizers = &gone, []string{"test.c60/keep"}

	got := c60Reconciled(t, removed)
	if c60Has(got, "apply-removed", "", -1) {
		t.Errorf("a pod removed with the stopped job is not a failed attempt: %+v", got)
	}
}

// Only the stop is left out. Still attempts: a kill before the fallback (a reboot or a power cut of the node), an
// error of its own after the fallback, and a kill on a node that did not fall back.
func TestOnlyTheStopIsLeftOutOfTheFailedAttempts(t *testing.T) {
	before := withCreated(attemptPod("apply-drain-before", "w1", c59Plan, corev1.PodFailed,
		[]corev1.ContainerStatus{ended("drain", 143, "Error", "", c59At.Add(10*time.Minute))}, nil), c59At.Add(9*time.Minute))
	ownError := withCreated(attemptPod("apply-drain-error", "w1", c59Plan, corev1.PodFailed,
		[]corev1.ContainerStatus{ended("drain", 1, "Error", "cannot evict pod", c59At.Add(17*time.Minute+40*time.Second))}, nil), c59At.Add(17*time.Minute+20*time.Second))
	otherNode := withCreated(attemptPod("apply-w2-killed", "w2", c59Plan, corev1.PodFailed,
		[]corev1.ContainerStatus{ended("drain", 143, "Error", "", c59At.Add(17*time.Minute+40*time.Second))}, nil), c59At.Add(17*time.Minute+20*time.Second))

	got := c60Reconciled(t, before, ownError, otherNode)
	for _, want := range []struct {
		pod  string
		code int32
	}{{"apply-drain-before", 143}, {"apply-drain-error", 1}, {"apply-w2-killed", 143}} {
		if !c60Has(got, want.pod, "drain", want.code) {
			t.Errorf("%s (exit code %d) is still a failed attempt: %+v", want.pod, want.code, got)
		}
	}
}
