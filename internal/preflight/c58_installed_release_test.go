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

package preflight

import (
	"testing"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
)

// C58 (L51 defect L1): a node upgraded by a tool that records the release it installs tells that release, so the first
// Release written after an upgrade done without it (a hand-upgraded cluster) is judged against it.
const sourceDeployment = "deployment"

func upgradedTo(manifest string) nodeprobe.Result {
	return nodeprobe.Result{OSImage: testOSImage, Source: sourceDeployment, ReleaseManifest: manifest, MarkerCurrent: true}
}

func TestInstalledReleaseFirstReleaseAfterARecordedUpgrade(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{
		irCP:     upgradedTo(publishedManifest + ":1.37.2-42.1"),
		irWorker: upgradedTo(publishedManifest + ":1.37.2-42.1"),
	}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-41.1-e3p.1", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightFailed,
		"downgrade refused: release 1.37.2-41.1-e3p.1 is older than release 1.37.2-42.1, which node cp1 was installed from")

	status = run(firstReleaseChecker(a), testRelease("1.37.2-42.1-e3p.8", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightPassed,
		"cp1: 1.37.2-42.1", "worker1: 1.37.2-42.1")
}

// Without a marker that describes the running snapshot (an older tool, or a stale marker) the check does not pass
// silently and does not block: it is Unknown, names the nodes, and the upgrade may start.
func TestInstalledReleaseUnknownWithoutACurrentMarker(t *testing.T) {
	stale := upgradedTo(publishedManifest + ":1.37.2-42.1")
	stale.MarkerCurrent = false
	a := &asker{answers: map[string]nodeprobe.Result{
		irCP:     stale,
		irWorker: {OSImage: testOSImage, Source: sourceDeployment},
	}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-42.1-e3p.8", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightUnknown,
		"No node said which release it was installed from", "cp1", "worker1")
	if !status.Passed || status.Pending {
		t.Errorf("an unknown check does not block the upgrade: %+v", status)
	}
	if s := Summary(status); !contains(s, "InstalledRelease") {
		t.Errorf("the unknown check is named in the condition: %q", s)
	}
}
