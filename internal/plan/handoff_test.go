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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParseHandoffSelector(t *testing.T) {
	def, err := ParseHandoffSelector("")
	if err != nil || metav1.FormatLabelSelector(def) != DefaultHandoffSelector {
		t.Fatalf("empty means Rancher's cluster agent: %v %v", def, err)
	}

	if off, err := ParseHandoffSelector(" none "); err != nil || off != nil {
		t.Errorf("none switches the handoff off: %v %v", off, err)
	}

	set, err := ParseHandoffSelector("app in (cattle-cluster-agent,fleet-agent)")
	if err != nil || len(set.MatchExpressions) != 1 || len(set.MatchExpressions[0].Values) != 2 {
		t.Errorf("a set selector: %+v %v", set, err)
	}

	for _, bad := range []string{"app in (", "!!"} {
		if _, err := ParseHandoffSelector(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestParseHandoffTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{"": DefaultHandoffTimeout, "2m": 2 * time.Minute, " 30s ": 30 * time.Second} {
		if got, err := ParseHandoffTimeout(value); err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", value, got, err, want)
		}
	}
	for _, bad := range []string{"10s", "soon", "-1m"} {
		if _, err := ParseHandoffTimeout(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// L29: the only worker of a 3 + 1 cluster is cordoned and not drained; Rancher's agent on it died with the reboot.
func TestHandoffTurnsTheCordonOfAnUndrainedNodeIntoADrainOfTheAgentOnly(t *testing.T) {
	selector, _ := ParseHandoffSelector("")
	r := Rollout{Handoff: selector, HandoffTimeout: 2 * time.Minute, DrainTimeout: time.Hour}

	worker, err := OSWorker("platform", "reg/os:2", "2", "1.2.0", false, 1)
	if err != nil {
		t.Fatal(err)
	}
	deadline := *worker.Spec.JobActiveDeadlineSecs
	r.Apply(worker, false)

	d := worker.Spec.Drain
	switch {
	case d == nil:
		t.Fatal("no drain: the agent would die with the reboot")
	case d.PodSelector == nil || d.PodSelector.MatchLabels["app"] != "cattle-cluster-agent":
		t.Errorf("the drain must be limited to the agent's pods: %+v", d.PodSelector)
	case d.Timeout == nil || d.Timeout.String() != "120s":
		t.Errorf("handoff timeout %v, want 120s (the Release's drain timeout is not for the handoff)", d.Timeout)
	case d.DisableEviction || d.Force:
		t.Errorf("the agent is evicted, never deleted or forced: %+v", d)
	case d.IgnoreDaemonSets == nil || !*d.IgnoreDaemonSets || d.DeleteEmptydirData == nil || !*d.DeleteEmptydirData:
		t.Errorf("kubectl drain must not stop at a DaemonSet or an emptyDir: %+v", d)
	}
	if !worker.Spec.Cordon || *worker.Spec.JobActiveDeadlineSecs != deadline {
		t.Errorf("the node stays cordoned and the job deadline unchanged: %+v", worker.Spec)
	}
	if worker.Annotations[AgentHandoffAnnotation] != "app=cattle-cluster-agent" || !IsAgentHandoff(worker) {
		t.Errorf("the plan says it hands the agent off: %v", worker.Annotations)
	}

	cp, _ := OSControlPlane("platform", "reg/os:2", "2", "1.2.0", false)
	Rollout{Handoff: selector}.Apply(cp, true)
	if cp.Spec.Drain == nil || cp.Spec.Drain.Timeout.String() != "180s" || !IsAgentHandoff(cp) {
		t.Errorf("the only control plane node hands off too, with the default timeout: %+v", cp.Spec.Drain)
	}
}

func TestHandoffLeavesDrainedProbeAndPrePullPlansAlone(t *testing.T) {
	selector, _ := ParseHandoffSelector("")

	drained := KubernetesWorker("platform", "1.2.0", "v1.37.2+rke2r1", true, 2)
	Rollout{Handoff: selector}.Apply(drained, false)
	if drained.Spec.Drain.PodSelector != nil || IsAgentHandoff(drained) {
		t.Errorf("a node that is drained has every pod evicted already: %+v", drained.Spec.Drain)
	}

	probe := NodeProbe("platform", "1.2.0", "reg/lcm:1", []string{"/manager", "probe-node"})
	prePull := OSPrePull("platform", "reg/os:2", "2", "1.2.0", "")
	for name, p := range map[string]bool{"probe": probe.Spec.Cordon, "pre-pull": prePull.Spec.Cordon} {
		if p {
			t.Fatalf("%s plan cordons", name)
		}
	}
	Rollout{Handoff: selector}.Apply(probe, false)
	Rollout{Handoff: selector}.Apply(prePull, false)
	if probe.Spec.Drain != nil || prePull.Spec.Drain != nil {
		t.Error("a plan that neither cordons nor drains a node never evicts anything")
	}

	off := KubernetesWorker("platform", "1.2.0", "v1.37.2+rke2r1", false, 1)
	Rollout{}.Apply(off, false)
	if off.Spec.Drain != nil || IsAgentHandoff(off) || IsAgentHandoff(nil) {
		t.Errorf("without a selector the plan only cordons, as before: %+v", off.Spec)
	}
}
