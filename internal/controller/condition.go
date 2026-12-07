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
	"errors"
	"fmt"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func setCondition(release *lifecyclev1alpha1.Release, conditionType string, status metav1.ConditionStatus, reason, message string) {
	apimeta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: release.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// componentsOnlyMessage is the message of the conditions of the phases that a change of the component
// configuration leaves out.
const componentsOnlyMessage = "Version %s is applied: only the configuration of the release components is reconciled, no node is upgraded"

// markNodePhasesApplied marks the phases that upgrade nodes as having nothing to do, because the version
// of the Release is the one that is applied. Called before initializePendingConditions.
func markNodePhasesApplied(release *lifecyclev1alpha1.Release, phases []upgrade.Phase) {
	for _, phase := range phases {
		if phase.VisitsNodes() {
			setCondition(release, phase.ConditionType(), metav1.ConditionTrue,
				lifecyclev1alpha1.VersionApplied, fmt.Sprintf(componentsOnlyMessage, release.Status.Version))
		}
	}
}

// componentsOnly reports whether the Release is reconciled for a change of its component configuration alone:
// its version was applied before this generation, and the phases that upgrade nodes were marked so when the
// conditions of this generation were set up.
func componentsOnly(release *lifecyclev1alpha1.Release, phases []upgrade.Phase) bool {
	if release.Status.Version == "" || release.Status.Version != release.Spec.Version {
		return false
	}

	marked := false
	for _, phase := range phases {
		if !phase.VisitsNodes() {
			continue
		}

		cond := apimeta.FindStatusCondition(release.Status.Conditions, phase.ConditionType())
		if cond == nil || cond.Reason != lifecyclev1alpha1.VersionApplied {
			return false
		}
		marked = true
	}

	return marked
}

// initializePendingConditions marks all upgrade relevant conditions as pending.
func initializePendingConditions(release *lifecyclev1alpha1.Release, phases []upgrade.Phase) {
	// apply LCM related condition before everything else.
	conditionType := upgrade.PhaseLCM.ConditionType()
	if apimeta.FindStatusCondition(release.Status.Conditions, conditionType) == nil {
		setCondition(release, conditionType, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradePending, "Waiting for LCM upgrade phase to complete")
	}

	if apimeta.FindStatusCondition(release.Status.Conditions, lifecyclev1alpha1.ConditionManifestResolved) == nil {
		setCondition(release, lifecyclev1alpha1.ConditionManifestResolved, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradePending, "Waiting for release manifest to be resolved")
	}

	for _, phase := range phases {
		conditionType = phase.ConditionType()
		if apimeta.FindStatusCondition(release.Status.Conditions, conditionType) == nil {
			setCondition(release, conditionType, metav1.ConditionFalse,
				lifecyclev1alpha1.UpgradePending, "Waiting for previous phases to complete")
		}
	}

	if apimeta.FindStatusCondition(release.Status.Conditions, lifecyclev1alpha1.ConditionApplied) == nil {
		setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradePending, "Upgrade pending")
	}
}

// setPhaseConditionFromError sets a failed condition based on a PhaseError.
func setPhaseConditionFromError(release *lifecyclev1alpha1.Release, err error) {
	if phaseErr, ok := errors.AsType[*upgrade.PhaseError](err); ok {
		setCondition(release, phaseErr.Phase.ConditionType(), metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradeFailed, phaseErr.Err.Error())
	}
}

// updatePhaseConditions updates the conditions for all phases from the reconciliation result.
func updatePhaseConditions(release *lifecyclev1alpha1.Release, result *upgrade.Result) {
	for phase, state := range result.PhaseStates {
		updatePhaseCondition(release, phase, state)
	}
}

// updatePhaseCondition updates the condition for a phase based on its observed status.
func updatePhaseCondition(release *lifecyclev1alpha1.Release, phase upgrade.Phase, state *upgrade.PhaseStatus) {
	conditionType := phase.ConditionType()
	conditionStatus := metav1.ConditionFalse

	if state.State == lifecyclev1alpha1.UpgradeSucceeded || state.State == lifecyclev1alpha1.UpgradeSkipped {
		// Only update if not already succeeded or skipped to preserve timestamp
		existing := apimeta.FindStatusCondition(release.Status.Conditions, conditionType)
		if existing != nil && existing.Status == metav1.ConditionTrue {
			return
		}
		conditionStatus = metav1.ConditionTrue
	}

	setCondition(release, conditionType, conditionStatus, state.State, state.Message)
}

// updateAppliedCondition sets the Applied condition based on all phase conditions.
func updateAppliedCondition(release *lifecyclev1alpha1.Release, phases []upgrade.Phase) {
	conditionTypes := append(make([]string, 0, 2+len(phases)), upgrade.PhaseLCM.ConditionType(), lifecyclev1alpha1.ConditionManifestResolved)
	for _, phase := range phases {
		conditionTypes = append(conditionTypes, phase.ConditionType())
	}

	// The checks before an upgrade count only where they were made: a Release that is reconciled without them,
	// or for its component configuration alone, has no such condition.
	if apimeta.FindStatusCondition(release.Status.Conditions, lifecyclev1alpha1.ConditionPreflightPassed) != nil {
		conditionTypes = append([]string{lifecyclev1alpha1.ConditionPreflightPassed}, conditionTypes...)
	}

	allSucceeded := true
	var failedCondition, inProgressCondition string

	for _, conditionType := range conditionTypes {
		cond := apimeta.FindStatusCondition(release.Status.Conditions, conditionType)
		if cond == nil {
			allSucceeded = false
			continue
		}

		if cond.Status != metav1.ConditionTrue {
			allSucceeded = false
			if cond.Reason == lifecyclev1alpha1.UpgradeFailed {
				failedCondition = conditionType
			} else if cond.Reason == lifecyclev1alpha1.UpgradeInProgress && inProgressCondition == "" {
				inProgressCondition = conditionType
			}
		}
	}

	switch {
	case allSucceeded:
		setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionTrue,
			lifecyclev1alpha1.UpgradeSucceeded, "All upgrade phases completed successfully")
	case failedCondition == lifecyclev1alpha1.ConditionPreflightPassed:
		// Nothing was changed: say why the upgrade does not start, not only that something failed.
		cond := apimeta.FindStatusCondition(release.Status.Conditions, failedCondition)
		setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradeFailed, fmt.Sprintf("Pre-flight checks failed, nothing was changed. %s", cond.Message))
	case failedCondition != "":
		setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradeFailed, fmt.Sprintf("%s failed", failedCondition))
	case inProgressCondition != "":
		setCondition(release, lifecyclev1alpha1.ConditionApplied, metav1.ConditionFalse,
			lifecyclev1alpha1.UpgradeInProgress, fmt.Sprintf("%s is in progress", inProgressCondition))
	}
}

// upgradeStarted reports whether a phase of the upgrade pipeline has got past waiting for its turn.
func upgradeStarted(release *lifecyclev1alpha1.Release, phases []upgrade.Phase) bool {
	for _, phase := range phases {
		cond := apimeta.FindStatusCondition(release.Status.Conditions, phase.ConditionType())
		if cond != nil && cond.Reason != lifecyclev1alpha1.UpgradePending {
			return true
		}
	}
	return false
}
