package v1alpha1

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
)

// A Release that waits before its start could not be withdrawn by its user (RUN-D, finding 2): delete refused, edit
// refused while "InProgress", and the applied release could not be set again.
func waitingRelease(applied, wanted, preflightReason string) *lifecyclev1alpha1.Release {
	rel := &lifecyclev1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "release", Generation: 3},
		Spec:       lifecyclev1alpha1.ReleaseSpec{Version: wanted, Registry: "registry.example.com/release"},
		Status: lifecyclev1alpha1.ReleaseStatus{Version: applied, ObservedGeneration: 3, Conditions: []metav1.Condition{
			{Type: lifecyclev1alpha1.ConditionApplied, Status: metav1.ConditionFalse, Reason: lifecyclev1alpha1.UpgradeInProgress},
		}},
	}
	if preflightReason != "" {
		status := metav1.ConditionFalse
		if preflightReason == lifecyclev1alpha1.UpgradeSucceeded || preflightReason == lifecyclev1alpha1.UpgradeSkipped {
			status = metav1.ConditionTrue
		}
		rel.Status.Conditions = append(rel.Status.Conditions,
			metav1.Condition{Type: lifecyclev1alpha1.ConditionPreflightPassed, Status: status, Reason: preflightReason})
	}

	return rel
}

func withVersion(rel *lifecyclev1alpha1.Release, version string) *lifecyclev1alpha1.Release {
	edited := rel.DeepCopy()
	edited.Spec.Version = version
	edited.Generation++

	return edited
}

func TestAnUpgradeThatWaitsBeforeItsStartCanBeGivenUp(t *testing.T) {
	ctx := context.Background()
	validator := &ReleaseValidator{}

	for _, reason := range []string{lifecyclev1alpha1.UpgradePending, lifecyclev1alpha1.UpgradeFailed} {
		waiting := waitingRelease("1.0.0", "1.1.0", reason)

		// The applied release is set again; other fields may be set back with it.
		back := withVersion(waiting, "1.0.0")
		back.Spec.DisableDrain = !back.Spec.DisableDrain
		if _, err := validator.ValidateUpdate(ctx, waiting, back); err != nil {
			t.Errorf("checks %s: setting the applied release again must be accepted: %v", reason, err)
		}

		// Another target is accepted as well, by the usual rules.
		if _, err := validator.ValidateUpdate(ctx, waiting, withVersion(waiting, "1.2.0")); err != nil {
			t.Errorf("checks %s: another target must be accepted: %v", reason, err)
		}
		if _, err := validator.ValidateUpdate(ctx, waiting, withVersion(waiting, "0.9.0")); err == nil || !strings.Contains(err.Error(), "must be greater than the currently applied one") {
			t.Errorf("checks %s: a release below the applied one stays refused: %v", reason, err)
		}

		// There is an applied release to go back to: the Release is not deleted, and the refusal says what to do.
		if _, err := validator.ValidateDelete(ctx, waiting); err == nil || !strings.Contains(err.Error(), "set version 1.0.0 again") {
			t.Errorf("checks %s: delete of a Release with an applied version: %v", reason, err)
		}

		// The first Release of a cluster has nothing to go back to: it can be deleted while it waits.
		if _, err := validator.ValidateDelete(ctx, waitingRelease("", "1.1.0", reason)); err != nil {
			t.Errorf("checks %s: the first Release of a cluster must be deletable while it waits: %v", reason, err)
		}
	}
}

func TestAnUpgradeThatHasStartedCanNotBeGivenUp(t *testing.T) {
	ctx := context.Background()
	validator := &ReleaseValidator{}

	// Checks passed (or skipped), or no outcome of the checks at all (an upgrade by an older Lifecycle Manager).
	for _, reason := range []string{lifecyclev1alpha1.UpgradeSucceeded, lifecyclev1alpha1.UpgradeSkipped, ""} {
		running := waitingRelease("1.0.0", "1.1.0", reason)
		if _, err := validator.ValidateUpdate(ctx, running, withVersion(running, "1.0.0")); err == nil || !strings.Contains(err.Error(), `cannot edit while upgrade is in "InProgress" state`) {
			t.Errorf("checks %q: an upgrade that has started is not edited: %v", reason, err)
		}
		if _, err := validator.ValidateDelete(ctx, running); err == nil {
			t.Errorf("checks %q: delete must be refused", reason)
		}
		if _, err := validator.ValidateDelete(ctx, waitingRelease("", "1.1.0", reason)); err == nil {
			t.Errorf("checks %q: the first Release is not deleted once its upgrade has started", reason)
		}
	}

	// A status that belongs to the generation before says nothing about this one.
	stale := waitingRelease("", "1.1.0", lifecyclev1alpha1.UpgradePending)
	stale.Generation = 4
	if _, err := validator.ValidateDelete(ctx, stale); err == nil {
		t.Error("a Release whose generation the controller has not seen is not deleted")
	}

	// An applied Release is as before: the same version with another option is refused, delete is refused.
	applied := waitingRelease("1.0.0", "1.0.0", "")
	applied.Status.Conditions[0] = metav1.Condition{Type: lifecyclev1alpha1.ConditionApplied, Status: metav1.ConditionTrue, Reason: lifecyclev1alpha1.UpgradeSucceeded}
	edited := withVersion(applied, "1.0.0")
	edited.Spec.DisableDrain = true
	if _, err := validator.ValidateUpdate(ctx, applied, edited); err == nil || !strings.Contains(err.Error(), "must come with an increment of the version") {
		t.Errorf("an applied Release: %v", err)
	}
	if _, err := validator.ValidateDelete(ctx, applied); err == nil {
		t.Error("an applied Release is not deleted")
	}
}
