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

package ha_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const chartDir = "../../charts/elemental-lifecycle-manager"

// rendered is the chart rendered by `helm template`, split into the objects the tests look at.
type rendered struct {
	deployment *appsv1.Deployment
	pdb        *policyv1.PodDisruptionBudget
	service    *corev1.Service
	leaderRole *rbacv1.Role
}

// render runs `helm template` (the binary in HELM or on the PATH; the test is skipped without it: the Helm engine is
// not among the module's dependencies) with the given values. An error is a refusal by the chart.
func render(t *testing.T, values map[string]any) (*rendered, error) {
	t.Helper()
	helmBin := os.Getenv("HELM")
	if helmBin == "" {
		var err error
		if helmBin, err = exec.LookPath("helm"); err != nil {
			t.Skip("helm is not installed; set HELM to the binary to render the chart")
		}
	}
	valuesFile := filepath.Join(t.TempDir(), "values.yaml")
	raw, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(valuesFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helmBin, "template", "elemental-lifecycle-manager", chartDir,
		"--namespace", "elemental-system", "--values", valuesFile)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, stderr.String())
	}
	files := map[string]string{}
	for _, doc := range strings.Split(string(output), "\n---") {
		name := ""
		for _, line := range strings.Split(doc, "\n") {
			if source, ok := strings.CutPrefix(line, "# Source: "); ok {
				name = source
				break
			}
		}
		files[name] += "\n---" + doc
	}

	out := &rendered{}
	for name, content := range files {
		for _, doc := range strings.Split(content, "\n---") {
			var meta struct{ Kind string }
			if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			var target any
			switch {
			case meta.Kind == "Deployment":
				out.deployment = &appsv1.Deployment{}
				target = out.deployment
			case meta.Kind == "PodDisruptionBudget":
				out.pdb = &policyv1.PodDisruptionBudget{}
				target = out.pdb
			case meta.Kind == "Service" && strings.HasSuffix(name, "webhook_service.yaml"):
				out.service = &corev1.Service{}
				target = out.service
			case meta.Kind == "Role" && strings.HasSuffix(name, "leader_election_rbac.yaml"):
				out.leaderRole = &rbacv1.Role{}
				target = out.leaderRole
			default:
				continue
			}
			if err := yaml.UnmarshalStrict([]byte(doc), target); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	if out.deployment == nil {
		t.Fatal("no Deployment rendered")
	}
	return out, nil
}

func mustRender(t *testing.T, values map[string]any) *rendered {
	t.Helper()
	r, err := render(t, values)
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	return r
}

func args(r *rendered) []string { return r.deployment.Spec.Template.Spec.Containers[0].Args }

func checkRollout(t *testing.T, r *rendered) {
	t.Helper()
	s := r.deployment.Spec.Strategy
	if s.Type != appsv1.RollingUpdateDeploymentStrategyType || s.RollingUpdate == nil ||
		s.RollingUpdate.MaxUnavailable.IntValue() != 0 || s.RollingUpdate.MaxSurge.IntValue() != 1 {
		t.Fatalf("strategy %+v: a rollout must start a new pod before it stops an old one", s)
	}
	c := r.deployment.Spec.Template.Spec.Containers[0]
	if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != "/readyz" {
		t.Fatalf("readiness probe %+v: must ask /readyz, which follows the webhook server", c.ReadinessProbe)
	}
	if c.Lifecycle == nil || c.Lifecycle.PreStop == nil || c.Lifecycle.PreStop.Sleep == nil ||
		c.Lifecycle.PreStop.Sleep.Seconds != 5 {
		t.Fatalf("preStop %+v: want a sleep of 5 s", c.Lifecycle)
	}
	if g := r.deployment.Spec.Template.Spec.TerminationGracePeriodSeconds; g == nil || *g != 15 {
		t.Fatalf("termination grace period %v, want 15 (5 s preStop + 10 s)", g)
	}
	if r.service == nil || r.service.Spec.PublishNotReadyAddresses {
		t.Fatal("the webhook Service must route to ready replicas only")
	}
}

func TestChartOneReplicaElectsWithoutBudget(t *testing.T) {
	r := mustRender(t, nil)
	if *r.deployment.Spec.Replicas != 1 {
		t.Fatalf("default replicas %d, want 1", *r.deployment.Spec.Replicas)
	}
	if !slices.Contains(args(r), "--leader-elect") || r.leaderRole == nil {
		t.Fatalf("one replica: leader election and its Role must be on (args %v)", args(r))
	}
	if r.pdb != nil {
		t.Fatal("one replica: a PodDisruptionBudget would block every drain of its node")
	}
	if r.deployment.Spec.Template.Spec.Affinity != nil {
		t.Fatalf("one replica: no affinity expected, got %+v", r.deployment.Spec.Template.Spec.Affinity)
	}
	if _, ok := r.deployment.Labels["lifecycle.suse.com/spread-replicas"]; ok {
		t.Fatal("one replica: nothing to spread")
	}
	checkRollout(t, r)
}

func TestChartTwoReplicas(t *testing.T) {
	r := mustRender(t, map[string]any{"replicaCount": 2})
	if *r.deployment.Spec.Replicas != 2 {
		t.Fatalf("replicas %d, want 2", *r.deployment.Spec.Replicas)
	}
	if !slices.Contains(args(r), "--leader-elect") || r.leaderRole == nil {
		t.Fatalf("two replicas: leader election and its Role must be on (args %v)", args(r))
	}
	selector := r.deployment.Spec.Selector.MatchLabels

	if r.pdb == nil {
		t.Fatal("two replicas: no PodDisruptionBudget")
	}
	if r.pdb.Spec.MinAvailable == nil || r.pdb.Spec.MinAvailable.IntValue() != 1 || r.pdb.Spec.MaxUnavailable != nil {
		t.Fatalf("budget %+v: want minAvailable 1", r.pdb.Spec)
	}
	if r.pdb.Spec.UnhealthyPodEvictionPolicy == nil ||
		*r.pdb.Spec.UnhealthyPodEvictionPolicy != policyv1.AlwaysAllow {
		t.Fatal("budget: a replica that is not ready must stay evictable")
	}
	if !equalLabels(r.pdb.Spec.Selector.MatchLabels, selector) {
		t.Fatalf("budget selector %v, Deployment selector %v", r.pdb.Spec.Selector.MatchLabels, selector)
	}

	aff := r.deployment.Spec.Template.Spec.Affinity
	if aff == nil || aff.PodAntiAffinity == nil || len(aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 0 ||
		len(aff.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("affinity %+v: want one preferred (not required) anti-affinity term", aff)
	}
	term := aff.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm
	if term.TopologyKey != "kubernetes.io/hostname" || !equalLabels(term.LabelSelector.MatchLabels, selector) {
		t.Fatalf("anti-affinity term %+v: want the pods of this Deployment, per node", term)
	}
	if r.deployment.Labels["lifecycle.suse.com/spread-replicas"] != "true" {
		t.Fatal("two replicas: the Deployment is not labelled for the Spreader")
	}
	checkRollout(t, r)
}

func TestChartUserAffinityWins(t *testing.T) {
	affinity := map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
		"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{
			map[string]any{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists"}}}}}}}
	r := mustRender(t, map[string]any{"replicaCount": 2, "affinity": affinity})
	aff := r.deployment.Spec.Template.Spec.Affinity
	if aff == nil || aff.NodeAffinity == nil || aff.PodAntiAffinity != nil {
		t.Fatalf("affinity %+v: the user's affinity replaces the default", aff)
	}

	r = mustRender(t, map[string]any{"replicaCount": 2, "podAntiAffinity": "none"})
	if r.deployment.Spec.Template.Spec.Affinity != nil {
		t.Fatal(`podAntiAffinity "none" still renders an affinity`)
	}
}

func TestChartBudgetSwitches(t *testing.T) {
	r := mustRender(t, map[string]any{"replicaCount": 2, "podDisruptionBudget": map[string]any{"enabled": false}})
	if r.pdb != nil {
		t.Fatal("podDisruptionBudget.enabled=false still renders a budget")
	}
	r = mustRender(t, map[string]any{"replicaCount": 3, "podDisruptionBudget": map[string]any{"minAvailable": 2}})
	if r.pdb == nil || r.pdb.Spec.MinAvailable.IntValue() != 2 {
		t.Fatalf("three replicas, minAvailable 2: %+v", r.pdb)
	}
}

func TestChartRefusesUnsafeSettings(t *testing.T) {
	for name, values := range map[string]map[string]any{
		"two replicas without election": {"replicaCount": 2, "leaderElection": map[string]any{"enabled": false}},
		"budget for one replica":        {"podDisruptionBudget": map[string]any{"enabled": true}},
		"budget keeps every replica":    {"replicaCount": 2, "podDisruptionBudget": map[string]any{"minAvailable": 2}},
	} {
		if _, err := render(t, values); err == nil {
			t.Errorf("%s: rendered, want a refusal", name)
		}
	}
}

func TestChartOneReplicaWithoutElection(t *testing.T) {
	r := mustRender(t, map[string]any{"leaderElection": map[string]any{"enabled": false}})
	if slices.Contains(args(r), "--leader-elect") || r.leaderRole != nil {
		t.Fatalf("leaderElection.enabled=false with one replica: args %v, role %v", args(r), r.leaderRole != nil)
	}
}

func equalLabels(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return len(a) > 0
}
