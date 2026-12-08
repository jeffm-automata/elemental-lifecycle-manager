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
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers/testutil"
)

const (
	testRegistry = "registry.example.com/e3p/rke2-manifest"
	testOSImage  = "registry.example.com/e3p/os:16.1-79.18"
)

func node(name, kubelet string, diskPressure bool) *corev1.Node {
	status := corev1.ConditionFalse
	if diskPressure {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: kubelet},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeDiskPressure, Status: status}},
		},
	}
}

func testRelease(target, applied string) *lifecyclev1alpha1.Release {
	return &lifecyclev1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: "elemental-system"},
		Spec:       lifecyclev1alpha1.ReleaseSpec{Version: target, Registry: testRegistry},
		Status:     lifecyclev1alpha1.ReleaseStatus{Version: applied},
	}
}

func goodFacts(_ context.Context, registry, version string) (*release.Facts, error) {
	return &release.Facts{Registry: registry, Version: version, Lineage: "suse-core", KubernetesVersion: "v1.37.2+rke2r1", OSImage: testOSImage}, nil
}

func free(gib float64) func(context.Context, string) (*FilesystemStats, error) {
	return func(context.Context, string) (*FilesystemStats, error) {
		return &FilesystemStats{NodeAvailableBytes: int64(gib * float64(1<<30)), NodeCapacityBytes: 40 << 30}, nil
	}
}

func checker(objects ...client.Object) *Checker {
	return &Checker{
		Client:         testutil.NewFakeClient(testutil.NewTestScheme(), objects...),
		ReadFacts:      goodFacts,
		ImageReachable: func(context.Context, string) error { return nil },
		NodeFilesystem: free(20),
		Now:            func() time.Time { return testNow },
	}
}

// testNow is the time of the checker of a test.
var testNow = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

// run makes the checks twice, half a minute apart: the free space of a node is judged on two readings that agree.
func run(c *Checker, rel *lifecyclev1alpha1.Release) *lifecyclev1alpha1.PreflightStatus {
	c.Run(context.Background(), rel)
	testNow = testNow.Add(30 * time.Second)
	return c.Run(context.Background(), rel)
}

func find(t *testing.T, status *lifecyclev1alpha1.PreflightStatus, name string) lifecyclev1alpha1.PreflightCheck {
	t.Helper()

	for _, c := range status.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check %s in %+v", name, status.Checks)
	return lifecyclev1alpha1.PreflightCheck{}
}

func expect(t *testing.T, c lifecyclev1alpha1.PreflightCheck, state lifecyclev1alpha1.PreflightCheckState, says ...string) {
	t.Helper()

	if c.State != state {
		t.Errorf("check %s is %s, want %s (%s)", c.Name, c.State, state, c.Message)
	}
	for _, text := range says {
		if !strings.Contains(c.Message, text) {
			t.Errorf("check %s: expected %q in %q", c.Name, text, c.Message)
		}
	}
}

func TestAllChecksPass(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", false), node("worker1", "v1.37.1+rke2r1", false))

	status := run(c, testRelease("1.37.2-32.1", ""))

	if !status.Passed || status.Version != "1.37.2-32.1" || status.CheckedAt == nil || len(status.Checks) != 3 {
		t.Fatalf("unexpected outcome %+v", status)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckUpgradePath), lifecyclev1alpha1.PreflightPassed, "is a valid upgrade from what the nodes run")
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckRegistryReachable), lifecyclev1alpha1.PreflightPassed, testRegistry+":1.37.2-32.1", testOSImage)
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPassed, "No node of 2 reports disk pressure", "at least 5.0 GiB free in two readings that agree")
	if Summary(status) != "All checks passed" {
		t.Errorf("summary: %s", Summary(status))
	}
}

func TestRegistryDown(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", false))
	c.ReadFacts = func(context.Context, string, string) (*release.Facts, error) {
		return nil, errors.New("fetching remote image: dial tcp 192.168.123.232:5000: connect: no route to host")
	}

	status := run(c, testRelease("1.37.2-32.1", "1.37.2-30.1"))

	if status.Passed {
		t.Fatal("an unreadable release manifest must block the upgrade")
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckRegistryReachable), lifecyclev1alpha1.PreflightFailed,
		"The release manifest "+testRegistry+":1.37.2-32.1 can not be read", "no route to host")
	// Not known is not the same as wrong.
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckUpgradePath), lifecyclev1alpha1.PreflightUnknown, "could not be checked")
	if s := Summary(status); !strings.HasPrefix(s, "The upgrade does not start: RegistryReachable:") {
		t.Errorf("summary: %s", s)
	}
}

func TestOSImageNotReadableFromThePodDoesNotBlock(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", false))
	c.ImageReachable = func(context.Context, string) error { return errors.New("connection refused") }

	status := run(c, testRelease("1.37.2-32.1", ""))

	if !status.Passed {
		t.Fatal("the nodes may reach the image through a mirror: this must not block")
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckRegistryReachable), lifecyclev1alpha1.PreflightUnknown, testOSImage, "registry mirror")
	if s := Summary(status); s != "No check failed. Could not be checked: RegistryReachable" {
		t.Errorf("summary: %s", s)
	}
}

func TestFullDisk(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", false), node("worker1", "v1.37.1+rke2r1", false), node("worker2", "v1.37.1+rke2r1", false))
	c.NodeFilesystem = func(_ context.Context, name string) (*FilesystemStats, error) {
		if name == "worker2" {
			return &FilesystemStats{NodeAvailableBytes: 300 << 20, NodeCapacityBytes: 40 << 30}, nil
		}
		return &FilesystemStats{NodeAvailableBytes: 20 << 30, NodeCapacityBytes: 40 << 30}, nil
	}

	status := run(c, testRelease("1.37.2-32.1", ""))

	if status.Passed {
		t.Fatal("a node without free space must block the upgrade")
	}
	disk := find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace)
	expect(t, disk, lifecyclev1alpha1.PreflightFailed, "node worker2 has 0.3 GiB free on its filesystem, an upgrade needs 5.0 GiB")
	if strings.Contains(disk.Message, "cp1") || strings.Contains(disk.Message, "worker1") {
		t.Errorf("only the node that is short of space is named: %s", disk.Message)
	}
}

func TestDiskPressureAndImageFilesystem(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", true), node("worker1", "v1.37.1+rke2r1", false))
	small := int64(1 << 30)
	c.NodeFilesystem = func(context.Context, string) (*FilesystemStats, error) {
		return &FilesystemStats{NodeAvailableBytes: 20 << 30, ImageAvailableBytes: &small}, nil
	}
	c.MinFreeDiskBytes = 2 << 30

	disk := find(t, run(c, testRelease("1.37.2-32.1", "")), lifecyclev1alpha1.PreflightCheckNodeDiskSpace)

	expect(t, disk, lifecyclev1alpha1.PreflightFailed, "node cp1 reports disk pressure",
		"node worker1 has 1.0 GiB free on the filesystem of its container images, an upgrade needs 2.0 GiB")
}

func TestFreeSpaceNotReadableDoesNotBlock(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", false))
	c.NodeFilesystem = func(context.Context, string) (*FilesystemStats, error) {
		return nil, errors.New(`nodes "cp1" is forbidden: cannot get resource "nodes/proxy"`)
	}

	status := run(c, testRelease("1.37.2-32.1", ""))

	if !status.Passed {
		t.Fatal("a check that could not be made does not block")
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightUnknown, "No node reports disk pressure", "nodes/proxy")

	c.NodeFilesystem = nil
	expect(t, find(t, c.Run(context.Background(), testRelease("1.37.2-32.1", "")), lifecyclev1alpha1.PreflightCheckNodeDiskSpace),
		lifecyclev1alpha1.PreflightPassed, "the free space is not read")
}

func TestInvalidUpgradePath(t *testing.T) {
	tests := []struct {
		name  string
		facts release.Facts
		node  string
		says  string
	}{
		{"another line", release.Facts{Lineage: "suse-core-k3s", KubernetesVersion: "v1.37.2+k3s1"}, "v1.37.1+rke2r1", "another line of releases"},
		{"withdrawn", release.Facts{Lineage: "suse-core", KubernetesVersion: "v1.37.2+rke2r1", Withdrawn: true, WithdrawnReason: "Defective: broken"}, "v1.37.1+rke2r1", "withdrawn by its publisher and can not be applied: Defective: broken"},
		{"downgrade", release.Facts{Lineage: "suse-core", KubernetesVersion: "v1.37.1+rke2r1"}, "v1.37.2+rke2r1", "downgrade refused"},
		{"skipped minor", release.Facts{Lineage: "suse-core", KubernetesVersion: "v1.39.0+rke2r1"}, "v1.37.2+rke2r1", "may not skip a Kubernetes minor version"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := checker(node("cp1", tt.node, false))
			c.ReadFacts = func(_ context.Context, registry, version string) (*release.Facts, error) {
				facts := tt.facts
				facts.Registry, facts.Version, facts.OSImage = registry, version, testOSImage
				return &facts, nil
			}

			status := run(c, testRelease("1.37.2-32.1", ""))

			if status.Passed {
				t.Fatal("an invalid upgrade path must block the upgrade")
			}
			expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckUpgradePath), lifecyclev1alpha1.PreflightFailed,
				"Release 1.37.2-32.1 is not a valid upgrade for this cluster", tt.says)
			// The registry answered, and the disks are fine: only what is wrong is reported as failed.
			expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckRegistryReachable), lifecyclev1alpha1.PreflightPassed)
			expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPassed)
		})
	}
}

func TestParseKubeletSummary(t *testing.T) {
	stats, err := ParseKubeletSummary([]byte(`{"node":{"nodeName":"cp1","fs":{"availableBytes":21474836480,"capacityBytes":42949672960},
		"runtime":{"imageFs":{"availableBytes":1073741824}}},"pods":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if stats.NodeAvailableBytes != 20<<30 || stats.NodeCapacityBytes != 40<<30 || stats.ImageAvailableBytes == nil || *stats.ImageAvailableBytes != 1<<30 {
		t.Errorf("unexpected stats %+v", stats)
	}

	if _, err = ParseKubeletSummary([]byte(`{"node":{}}`)); err == nil {
		t.Error("a summary without the node filesystem is an error, not zero free space")
	}
	if _, err = ParseKubeletSummary([]byte(`not json`)); err == nil {
		t.Error("expected an error")
	}
}

// What the lab saw (RUN-B, finding 2): right after a 14 GB file was written the node showed 4.7 GB free, 40 to 60
// seconds later 7.5 and 9.1 GiB, two minutes later 15 GB, with the file still there. A verdict on any one of these
// readings is worth nothing.
func TestFreeSpaceIsJudgedOnlyOnReadingsThatAgree(t *testing.T) {
	gb := func(v float64) int64 { return int64(v * float64(1<<30)) }
	free := gb(4.4)
	c := checker(node("cp1", "v1.37.1+rke2r1", false))
	c.NodeFilesystem = func(context.Context, string) (*FilesystemStats, error) {
		return &FilesystemStats{NodeAvailableBytes: free, NodeCapacityBytes: 40 << 30}, nil
	}
	rel := testRelease("1.37.2-32.1", "")
	step := func(seconds int, now float64) *lifecyclev1alpha1.PreflightStatus {
		testNow = testNow.Add(time.Duration(seconds) * time.Second)
		free = gb(now)
		return c.Run(context.Background(), rel)
	}

	// First reading: no verdict, the upgrade waits, nothing is reported as failed.
	status := step(0, 4.4)
	if status.Passed || !status.Pending {
		t.Fatalf("one reading is no verdict: %+v", status)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPending, "node cp1 has 4.4 GiB free", "a second reading")
	if s := Summary(status); !strings.HasPrefix(s, "The upgrade has not started yet, a check has no verdict: NodeDiskSpace:") {
		t.Errorf("summary: %s", s)
	}

	// A look too soon after is not a second reading.
	if status = step(5, 9.1); !status.Pending {
		t.Fatalf("5 seconds later is not a second reading: %+v", status)
	}

	// The number is moving, as in the lab: still no verdict, and it says so.
	status = step(40, 7.5)
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPending, "is changing (4.4 GiB, then 7.5 GiB")
	status = step(30, 9.1)
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPending, "is changing (7.5 GiB, then 9.1 GiB")
	if status.Passed {
		t.Fatal("the lab case: 7.5 and 9.1 GiB while the number moves must not pass")
	}

	// It has settled above the need: passes on the lower of the two readings that agree.
	step(60, 15.0)
	status = step(30, 15.1)
	if !status.Passed || status.Pending {
		t.Fatalf("two readings that agree above the need: %+v", status.Checks)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPassed, "lowest: 15.0 GiB on node cp1")

	// And settled below the need: fails, on two readings.
	step(30, 4.5)
	status = step(30, 4.4)
	if status.Passed || status.Pending {
		t.Fatalf("two readings that agree below the need: %+v", status.Checks)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightFailed, "node cp1 has 4.4 GiB free on its filesystem, an upgrade needs 5.0 GiB")
}

func TestFreeSpaceThatNeverSettlesFailsInTheEnd(t *testing.T) {
	free := int64(20 << 30)
	c := checker(node("cp1", "v1.37.1+rke2r1", false))
	c.NodeFilesystem = func(context.Context, string) (*FilesystemStats, error) {
		free -= 1 << 30
		return &FilesystemStats{NodeAvailableBytes: free}, nil
	}

	var status *lifecyclev1alpha1.PreflightStatus
	for i := 0; i < 10; i++ {
		testNow = testNow.Add(30 * time.Second)
		status = c.Run(context.Background(), testRelease("1.37.2-32.1", ""))
		if !status.Pending {
			break
		}
	}
	if status.Passed || status.Pending {
		t.Fatalf("a disk that loses a gigabyte every half minute must end as failed: %+v", status.Checks)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightFailed, "does not settle")
}

// A reading from long ago says nothing about now: the next one starts again.
func TestAnOldReadingIsNotCompared(t *testing.T) {
	c := checker(node("cp1", "v1.37.1+rke2r1", false))
	rel := testRelease("1.37.2-32.1", "")

	c.Run(context.Background(), rel)
	testNow = testNow.Add(time.Hour)
	if status := c.Run(context.Background(), rel); !status.Pending {
		t.Fatalf("an hour later the first reading is too old: %+v", status.Checks)
	}
	testNow = testNow.Add(30 * time.Second)
	if status := c.Run(context.Background(), rel); !status.Passed {
		t.Fatalf("then two fresh readings agree: %+v", status.Checks)
	}
}

// What the lab saw (RUN-D, the first cluster with this check and more than one node): the checks ran every 2
// seconds, each node was read at a slightly different moment of a run, a node agreed in the one run that fell 20
// seconds after its reading and was "too close" again in the next, and no run saw all five agreed. The check was
// Pending for 14 minutes, until the run was stopped.
func TestAVerdictHoldsBetweenComparisons(t *testing.T) {
	gb := func(v float64) int64 { return int64(v * float64(1<<30)) }
	free := gb(28)
	c := checker(node("cp1", "v1.37.1+rke2r1", false), node("cp2", "v1.37.1+rke2r1", false), node("cp3", "v1.37.1+rke2r1", false),
		node("worker1", "v1.37.1+rke2r1", false), node("worker2", "v1.37.1+rke2r1", false))
	c.NodeFilesystem = func(context.Context, string) (*FilesystemStats, error) {
		return &FilesystemStats{NodeAvailableBytes: free, NodeCapacityBytes: 40 << 30}, nil
	}
	// Every look at the clock is a little later than the one before, by an amount that changes: the nodes of
	// one run are read up to a second apart, and not the same distance apart in every run.
	calls := 0
	c.Now = func() time.Time {
		calls++
		testNow = testNow.Add(time.Duration(50+(calls*37)%400) * time.Millisecond)
		return testNow
	}
	rel := testRelease("1.37.2-32.1", "")
	every2s := func() *lifecyclev1alpha1.PreflightStatus {
		testNow = testNow.Add(2 * time.Second)
		return c.Run(context.Background(), rel)
	}

	start, passedAt := testNow, time.Duration(-1)
	for i := 0; i < 60; i++ {
		status := every2s()
		if status.Passed && passedAt < 0 {
			passedAt = testNow.Sub(start)
		}
		if passedAt >= 0 && !status.Passed {
			t.Fatalf("passed after %s and not any more after %s with nothing changed: %+v", passedAt, testNow.Sub(start), status.Checks)
		}
	}
	if passedAt < 0 || passedAt > time.Minute {
		t.Fatalf("five steady nodes read every 2 seconds must pass within a minute, passed after %s", passedAt)
	}

	// A disk that is filled between two runs takes the verdict away at once: never a pass on the old pair.
	free = gb(3)
	status := every2s()
	if status.Passed || !status.Pending {
		t.Fatalf("2 seconds after the free space fell from 28 to 3 GiB there is no verdict: %+v", status.Checks)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightPending, "is changing (28.0 GiB, then 3.0 GiB")
	for i := 0; i < 20; i++ {
		if status = every2s(); status.Passed {
			t.Fatalf("a full disk passed: %+v", status.Checks)
		}
	}
	if status.Pending {
		t.Fatalf("40 seconds of 3 GiB is a verdict: %+v", status.Checks)
	}
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckNodeDiskSpace), lifecyclev1alpha1.PreflightFailed, "3.0 GiB free", "an upgrade needs 5.0 GiB")
}
