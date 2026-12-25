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

	corev1 "k8s.io/api/core/v1"

	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
)

// asker answers like the node probe: answers for the named nodes; the others are missing until timedOut.
type asker struct {
	answers  map[string]nodeprobe.Result
	timedOut bool
	err      error
	calls    int
	version  string
}

func (a *asker) ask(_ context.Context, rel *lifecyclev1alpha1.Release, nodes []corev1.Node) (map[string]nodeprobe.Result, []string, bool, error) {
	a.calls++
	a.version = rel.Spec.Version
	if a.err != nil {
		return nil, nil, false, a.err
	}
	var missing []string
	for _, n := range nodes {
		if _, ok := a.answers[n.Name]; !ok {
			missing = append(missing, n.Name)
		}
	}
	return a.answers, missing, a.timedOut, nil
}

func installedFrom(manifest string) nodeprobe.Result {
	return nodeprobe.Result{OSImage: testOSImage, Source: "marker", ReleaseManifest: manifest}
}

const (
	publishedManifest = "registry.example.com/beta/uc/rke2/rke2-manifest"
	irCP              = "cp1"
	irWorker          = "worker1"
	irRepository      = "rke2-manifest"
)

func firstReleaseChecker(a *asker) *Checker {
	c := checker(node(irCP, "v1.37.2+rke2r1", false), node(irWorker, "v1.37.2+rke2r1", false))
	c.AskNodes = a.ask
	return c
}

func TestInstalledReleaseFirstReleaseNewerOfTheSameLine(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{
		irCP:     installedFrom(publishedManifest + ":1.37.2-41.1"),
		irWorker: installedFrom(publishedManifest + ":1.37.2-41.1"),
	}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-42.1-e3p.5", ""))

	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightPassed,
		"cp1: 1.37.2-41.1", "worker1: 1.37.2-41.1")
	if !status.Passed || a.version != "1.37.2-42.1-e3p.5" {
		t.Errorf("a carried release after the published one of its line passes: %+v (asked for %q)", status, a.version)
	}
}

// The case that the webhook can not see: same Kubernetes version, older release.
func TestInstalledReleaseFirstReleaseOlderThanTheInstallationIsRefused(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{
		irCP:     installedFrom(publishedManifest + ":1.37.2-42.1"),
		irWorker: installedFrom(publishedManifest + ":1.37.2-42.1"),
	}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-41.1-e3p.1", ""))

	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightFailed,
		"downgrade refused: release 1.37.2-41.1-e3p.1 is older than release 1.37.2-42.1, which node cp1 was installed from",
		"delete this Release to give the upgrade up")
	if status.Passed || status.Pending {
		t.Errorf("the upgrade must not start: %+v", status)
	}
	if s := Summary(status); s == "" || !contains(s, "InstalledRelease") {
		t.Errorf("the reason goes into the condition: %q", s)
	}
	// The kubelet versions are equal: the rules of the webhook pass this target.
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckUpgradePath), lifecyclev1alpha1.PreflightPassed)
}

func TestInstalledReleaseFirstReleaseOfAnotherLineIsRefused(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{
		irCP:     installedFrom("registry.example.com/solutions/edge-manifest:3.5.0"),
		irWorker: installedFrom(publishedManifest + ":1.37.2-41.1"),
	}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-42.1-e3p.5", ""))

	c := find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease)
	expect(t, c, lifecyclev1alpha1.PreflightFailed,
		"release 1.37.2-42.1-e3p.5 comes from another line of releases (repository rke2-manifest): node cp1 was installed from release 3.5.0 of the repository edge-manifest")
	if contains(c.Message, "worker1") {
		t.Errorf("only the node that is of another line is named: %q", c.Message)
	}
}

func TestInstalledReleaseWaitsForTheNodesAndThenJudgesWhatItHas(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{irCP: installedFrom(publishedManifest + ":1.37.2-41.1")}}
	c := firstReleaseChecker(a)

	status := run(c, testRelease("1.37.2-42.1-e3p.5", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightPending, "1 of 2 have answered")
	if status.Passed || !status.Pending {
		t.Errorf("no verdict while the nodes are asked: %+v", status)
	}

	a.timedOut = true
	status = run(c, testRelease("1.37.2-42.1-e3p.5", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightPassed, "cp1: 1.37.2-41.1", "not told by: worker1")
	if !status.Passed {
		t.Errorf("a node that does not answer in time does not block: %+v", status)
	}
}

func TestInstalledReleaseUnknownDoesNotBlock(t *testing.T) {
	upgraded := nodeprobe.Result{OSImage: testOSImage, Source: "deployment", ReleaseManifest: publishedManifest + ":1.37.2-42.1"}
	a := &asker{answers: map[string]nodeprobe.Result{irCP: upgraded, irWorker: {Error: "no marker"}}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-41.1-e3p.1", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightUnknown, "No node said", "cp1, worker1")
	if !status.Passed {
		t.Errorf("nothing known, nothing refused: %+v", status)
	}

	broken := &asker{err: errors.New("plans are forbidden")}
	status = run(firstReleaseChecker(broken), testRelease("1.37.2-42.1-e3p.5", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightUnknown, "plans are forbidden")
}

func TestInstalledReleaseIsOnlyCheckedForTheFirstRelease(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{irCP: installedFrom(publishedManifest + ":9.9.9")}}
	status := run(firstReleaseChecker(a), testRelease("1.37.2-42.1-e3p.5", "1.37.2-41.1-e3p.1"))
	for _, c := range status.Checks {
		if c.Name == lifecyclev1alpha1.PreflightCheckInstalledRelease {
			t.Errorf("an applied release is what the cluster runs; the installation is not asked: %+v", c)
		}
	}
	if a.calls != 0 {
		t.Errorf("the nodes were asked %d times", a.calls)
	}

	noProbe := checker(node(irCP, "v1.37.2+rke2r1", false))
	status = run(noProbe, testRelease("1.37.2-42.1-e3p.5", ""))
	if len(status.Checks) != 3 {
		t.Errorf("without the probe the checks are the three of before: %+v", status.Checks)
	}
}

func TestRepositoryName(t *testing.T) {
	for in, want := range map[string]string{
		"oci://" + publishedManifest:                          irRepository,
		"registry.example.com:5000/e3p/" + irRepository + "/": irRepository,
		irRepository + ":1.0":                                 irRepository,
	} {
		if got := repositoryName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// C54: a release of the same repository whose manifest states another line (RUN-B's fixture "other line") is refused for
// the first Release too: the line of the installed release is read from its registry, once per release.
func TestInstalledReleaseFirstReleaseOfAnotherLineInTheSameRepository(t *testing.T) {
	a := &asker{answers: map[string]nodeprobe.Result{
		irCP:     installedFrom(testRegistry + ":1.37.2-42.1-e3p.6"),
		irWorker: installedFrom(testRegistry + ":1.37.2-42.1-e3p.6"),
	}}
	c := firstReleaseChecker(a)
	reads := 0
	c.ReadFacts = func(ctx context.Context, registry, version string) (*release.Facts, error) {
		f, _ := goodFacts(ctx, registry, version)
		if version == "1.37.2-99.1-fixture-other-line" {
			f.Lineage = "e3p-test-fixture-other-line"
		} else {
			reads++
		}
		return f, nil
	}
	status := run(c, testRelease("1.37.2-99.1-fixture-other-line", ""))
	expect(t, find(t, status, lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightFailed,
		"release 1.37.2-99.1-fixture-other-line belongs to another line of releases (e3p-test-fixture-other-line): node cp1 was installed from release 1.37.2-42.1-e3p.6 of the line suse-core")
	if reads != 2 {
		t.Errorf("the installed release is read once per run of the checks (two runs), not once per node: %d reads", reads)
	}

	// The same line, newer: passes; an installed release that can not be read leaves the line unjudged.
	expect(t, find(t, run(c, testRelease("1.37.2-42.1-e3p.7", "")), lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightPassed)
	c.ReadFacts = func(ctx context.Context, registry, version string) (*release.Facts, error) {
		if version == "1.37.2-42.1-e3p.6" {
			return nil, errors.New("registry down")
		}
		f, _ := goodFacts(ctx, registry, version)
		f.Lineage = "e3p-test-fixture-other-line"
		return f, nil
	}
	expect(t, find(t, run(c, testRelease("1.37.2-99.1-fixture-other-line", "")), lifecyclev1alpha1.PreflightCheckInstalledRelease), lifecyclev1alpha1.PreflightPassed)
}
