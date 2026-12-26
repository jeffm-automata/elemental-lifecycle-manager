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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
)

// C58: a node that fell back from its trial boot is named in the Release with the phase, once per node and plan.
func TestTrialFallbacksAreKeptInTheReleaseWithThePhase(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 12, 26, 1, 16, 0, 0, time.UTC))
	message := plan.TrialFallbackPrefix + " node w1 fell back from the trial boot of OS image reg/os:2 (snapshot 3) to snapshot 2 in phase OS: x"
	attempt := func(pod string, code int32, msg string) lifecyclev1alpha1.FailedAttempt {
		return lifecyclev1alpha1.FailedAttempt{Node: "w1", Plan: "elemental-os-worker-16-1", Pod: pod, Container: "upgrade",
			ExitCode: new(code), Reason: "Error", Message: msg, At: &at}
	}

	log := &reconcilers.AttemptLog{}
	r := &ReleaseReconciler{Attempts: log}
	release := &lifecyclev1alpha1.Release{}

	log.Record(attempt("apply-err", 1, "ERROR: the OS upgrade failed."), attempt("apply-fell1", plan.TrialFallbackExitCode, message))
	r.keepAttempts(release)
	log.Record(attempt("apply-fell1", plan.TrialFallbackExitCode, message), attempt("apply-fell2", plan.TrialFallbackExitCode, message))
	r.keepAttempts(release)

	if len(release.Status.FailedAttempts) != 3 {
		t.Errorf("every attempt is kept as before: %+v", release.Status.FailedAttempts)
	}
	want := []lifecyclev1alpha1.TrialFallback{{Node: "w1", Phase: "OS", Plan: "elemental-os-worker-16-1", Message: message, At: &at}}
	if len(release.Status.TrialFallbacks) != 1 || release.Status.TrialFallbacks[0].Node != want[0].Node ||
		release.Status.TrialFallbacks[0].Phase != want[0].Phase || release.Status.TrialFallbacks[0].Plan != want[0].Plan ||
		release.Status.TrialFallbacks[0].Message != want[0].Message {
		t.Errorf("one fallback, with node and phase: %+v", release.Status.TrialFallbacks)
	}

	// An exit code 3 without the fallback's text is not a fallback.
	other := &lifecyclev1alpha1.Release{}
	log.Record(attempt("apply-3", plan.TrialFallbackExitCode, "something else"))
	r.keepAttempts(other)
	if len(other.Status.TrialFallbacks) != 0 {
		t.Errorf("not a fallback: %+v", other.Status.TrialFallbacks)
	}
}

// C59: a fallen-back node whose upgrade is tried again on request is no longer named as fallen back, also when the
// attempts of the same reconcile still show the fallback that was retried.
func TestARetriedFallbackIsForgottenByTheRelease(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 12, 26, 1, 16, 0, 0, time.UTC))
	message := plan.TrialFallbackPrefix + " node w1 fell back from the trial boot of OS image reg/os:2 (snapshot 3) to snapshot 2 in phase OS: x"
	fallback := func(node, pod string) lifecyclev1alpha1.FailedAttempt {
		return lifecyclev1alpha1.FailedAttempt{Node: node, Plan: "elemental-os-worker-16-1", Pod: pod, Container: "upgrade",
			ExitCode: new(int32(plan.TrialFallbackExitCode)), Reason: "Error", Message: message, At: &at}
	}

	log := &reconcilers.AttemptLog{}
	r := &ReleaseReconciler{Attempts: log}
	release := &lifecyclev1alpha1.Release{}
	log.Record(fallback("w1", "apply-fell1"), fallback("w2", "apply-fell-w2"))
	r.keepAttempts(release)
	if len(release.Status.TrialFallbacks) != 2 {
		t.Fatalf("two fallbacks: %+v", release.Status.TrialFallbacks)
	}

	log.Record(fallback("w1", "apply-fell2"))
	log.RecordRetry("elemental-os-worker-16-1", "w1")
	r.keepAttempts(release)
	if len(release.Status.TrialFallbacks) != 1 || release.Status.TrialFallbacks[0].Node != "w2" {
		t.Errorf("only the node that was not retried is named: %+v", release.Status.TrialFallbacks)
	}

	log.RecordRetry("elemental-os-worker-16-1", "w2")
	r.keepAttempts(release)
	if release.Status.TrialFallbacks != nil {
		t.Errorf("none left: %+v", release.Status.TrialFallbacks)
	}
}
