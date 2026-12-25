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
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
)

// Agent handoff: a node that is cordoned and not drained (the only node of its role, or every node when the
// Release disables the drain) keeps its pods until its upgrade job reboots it. Among them may be the pods of an
// agent that a management system reaches the cluster through: Rancher's cattle-cluster-agent. When such a pod is
// killed by the reboot the management system loses that connection until the pod has come back on the same node
// (lab run L29: Rancher showed the cluster unavailable for 35 to 40 s at the reboot of the only worker, which ran
// one of the two agents).
//
// The handoff evicts the selected pods first: the plan's cordon becomes a drain limited to them (SUC's drain spec
// with a pod selector; kubectl drain cordons the node and evicts only the pods that match). The eviction API is
// used, so a PodDisruptionBudget is respected, and their Deployment starts the replacements on other nodes before
// the node goes down. Nothing else on the node is evicted. A cluster without such pods (no Rancher) gets a drain
// that matches nothing and only cordons, as before.

const (
	// DefaultHandoffSelector selects the pods of Rancher's cluster agent.
	DefaultHandoffSelector = "app=cattle-cluster-agent"
	// DefaultHandoffTimeout bounds the evictions of the handoff. A PodDisruptionBudget that never allows one makes
	// the drain fail after it; SUC then starts the job again.
	DefaultHandoffTimeout = 3 * time.Minute
	// MinHandoffTimeout is the shortest timeout that is accepted: the replacement has to be scheduled and started.
	MinHandoffTimeout = 30 * time.Second
	// AgentHandoffAnnotation records on a plan the selector of the pods that its cordon-only nodes hand off.
	AgentHandoffAnnotation = "lifecycle.suse.com/agent-handoff"
)

// ParseHandoffSelector reads the setting ELEMENTAL_AGENT_HANDOFF: empty means DefaultHandoffSelector, "none"
// switches the handoff off (nil), anything else is a label selector such as "app in (cattle-cluster-agent,x)".
func ParseHandoffSelector(value string) (*metav1.LabelSelector, error) {
	value = strings.TrimSpace(value)
	switch value {
	case "":
		value = DefaultHandoffSelector
	case "none":
		return nil, nil
	}

	selector, err := metav1.ParseToLabelSelector(value)
	if err != nil {
		return nil, fmt.Errorf("parsing the pod selector %q: %w", value, err)
	}
	if len(selector.MatchLabels) == 0 && len(selector.MatchExpressions) == 0 {
		return nil, fmt.Errorf("the pod selector %q selects every pod; use \"none\" to switch the handoff off", value)
	}

	return selector, nil
}

// ParseHandoffTimeout reads the setting ELEMENTAL_AGENT_HANDOFF_TIMEOUT: empty means DefaultHandoffTimeout,
// otherwise a duration of at least MinHandoffTimeout such as "2m".
func ParseHandoffTimeout(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultHandoffTimeout, nil
	}

	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("parsing %q: %w", value, err)
	}
	if d < MinHandoffTimeout {
		return 0, fmt.Errorf("%s is shorter than %s", d, MinHandoffTimeout)
	}

	return d, nil
}

// agentHandoff turns the cordon of a plan into a drain that evicts only the pods the selector matches.
func agentHandoff(p *upgradecattlev1.Plan, selector *metav1.LabelSelector, timeout time.Duration) {
	if timeout <= 0 {
		timeout = DefaultHandoffTimeout
	}

	t := intstr.FromString(fmt.Sprintf("%ds", int64(timeout.Seconds())))
	deleteEmptyDirData := true
	ignoreDaemonSets := true
	p.Spec.Drain = &upgradecattlev1.DrainSpec{
		Timeout:            &t,
		PodSelector:        selector.DeepCopy(),
		DeleteEmptydirData: &deleteEmptyDirData,
		IgnoreDaemonSets:   &ignoreDaemonSets,
	}

	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[AgentHandoffAnnotation] = metav1.FormatLabelSelector(selector)
}

// IsAgentHandoff reports whether the drain of a plan is the agent handoff, not a drain of the node.
func IsAgentHandoff(p *upgradecattlev1.Plan) bool {
	return p != nil && p.Spec.Drain != nil && p.Spec.Drain.PodSelector != nil && p.Annotations[AgentHandoffAnnotation] != ""
}
