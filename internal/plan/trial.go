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
	"strconv"
	"strings"

	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// TrialFallbackExitCode is the exit code of the upgrade step of an OS plan on a node that fell back from the trial
	// boot of the target OS image to the snapshot it ran before. The step says so in its termination message, which
	// starts with TrialFallbackPrefix, and does not upgrade the node again.
	TrialFallbackExitCode = 3
	// TrialFallbackPrefix starts the termination message of an upgrade step that found its node fallen back.
	TrialFallbackPrefix = "ELEMENTAL-TRIAL-FALLBACK:"
	// TrialRetryAnnotation on a Node holds a retry request (the value of lifecyclev1alpha1.RetryRequestedAnnotation of
	// the Release) that lets the upgrade step upgrade the node again after it fell back from a trial boot. The step
	// takes each value once.
	TrialRetryAnnotation = "lifecycle.suse.com/trial-retry"

	// DefaultTrialTimeout is the time in seconds that the new snapshot has to become healthy on its trial boot.
	// A node of a cluster is healthy when its kubelet runs and the API server reports the node Ready; after the
	// reboot of an upgrade that has taken up to 5 minutes on a control plane node of a degraded cluster.
	DefaultTrialTimeout = 900
	// DefaultTrialStable is the time in seconds the health check has to hold before the trial is confirmed.
	DefaultTrialStable = 60

	envReleaseManifest = "ELEMENTAL_UPGRADE_RELEASE_MANIFEST"
	envTrial           = "ELEMENTAL_OS_TRIAL"
	envTrialTimeout    = "ELEMENTAL_OS_TRIAL_TIMEOUT"
	envTrialStable     = "ELEMENTAL_OS_TRIAL_STABLE"
	envTrialHealth     = "ELEMENTAL_OS_TRIAL_HEALTH"

	envTrialUncordonFallback = "ELEMENTAL_OS_TRIAL_UNCORDON_FALLBACK"
)

// OSUpgrade is what the upgrade step of an OS plan is told besides the OS image.
type OSUpgrade struct {
	// ReleaseManifest is the URI of the release manifest whose OS image the plan installs. A tool that knows
	// 'upgrade --release-manifest' records it in the release marker of the new snapshot. Empty: not told.
	ReleaseManifest string
	// Trial makes the step upgrade with the tool's trial boot when the tool of the OS image can: the new snapshot
	// is booted once and kept only when the node is healthy again; otherwise the node falls back to the snapshot
	// it ran before, without help.
	Trial bool
	// TrialTimeout and TrialStable are the trial timeout and the time the health check has to hold, in seconds.
	// Zero takes the defaults.
	TrialTimeout int
	TrialStable  int
	// TrialHealth replaces the health check of the trial boot (a command for /bin/sh -c on the node). Empty: the
	// node's kubelet answers and the API server reports the node Ready.
	TrialHealth string
}

// Validate refuses settings that the tool would refuse at the upgrade.
func (o OSUpgrade) Validate() error {
	timeout, stable := o.timeouts()
	if timeout <= 0 || stable < 0 || stable >= timeout {
		return fmt.Errorf("the trial timeout (%d s) must be positive and longer than the stable time of the health check (%d s)", timeout, stable)
	}
	return nil
}

func (o OSUpgrade) timeouts() (timeout, stable int) {
	timeout, stable = o.TrialTimeout, o.TrialStable
	if timeout == 0 {
		timeout = DefaultTrialTimeout
	}
	if stable == 0 {
		stable = DefaultTrialStable
	}
	return timeout, stable
}

// Apply passes the settings to the upgrade step of an OS plan in its environment; with neither a release manifest
// nor a trial it changes nothing. The step reads them; a step
// whose tool cannot boot on trial upgrades as before and says so, and the 'upgrader' of the OS image passes the
// release manifest on to the tool through the same environment.
func (o OSUpgrade) Apply(p *upgradecattlev1.Plan) {
	if p == nil || p.Spec.Upgrade == nil {
		return
	}

	var env []corev1.EnvVar
	if manifest := strings.TrimSpace(o.ReleaseManifest); manifest != "" {
		env = append(env, corev1.EnvVar{Name: envReleaseManifest, Value: manifest})
	}
	// Without a trial the plan gets no trial setting at all: the step's default is no trial, and a plan of a
	// Lifecycle Manager with the trial switched off is the plan it was before.
	if o.Trial {
		timeout, stable := o.timeouts()
		env = append(env,
			corev1.EnvVar{Name: envTrial, Value: "true"},
			corev1.EnvVar{Name: envTrialTimeout, Value: strconv.Itoa(timeout)},
			corev1.EnvVar{Name: envTrialStable, Value: strconv.Itoa(stable)},
		)
		if health := strings.TrimSpace(o.TrialHealth); health != "" {
			env = append(env, corev1.EnvVar{Name: envTrialHealth, Value: health})
		}
	}

	for _, e := range env {
		p.Spec.Upgrade.Env = setEnv(p.Spec.Upgrade.Env, e)
	}
}

// ReleaseManifestURI returns the URI of the release manifest of a release, as the release marker names it.
func ReleaseManifestURI(registry, version string) string {
	registry = strings.TrimSpace(registry)
	if registry == "" || version == "" {
		return ""
	}
	return "oci://" + strings.TrimPrefix(registry, "oci://") + ":" + version
}

// HasTrial reports whether the upgrade step of a plan is told to upgrade with a trial boot.
func HasTrial(p *upgradecattlev1.Plan) bool {
	if p == nil || p.Spec.Upgrade == nil {
		return false
	}
	for _, e := range p.Spec.Upgrade.Env {
		if e.Name == envTrial {
			enabled, err := strconv.ParseBool(e.Value)
			return err == nil && enabled
		}
	}
	return false
}

// IsTrialFallback reports whether a container of an OS plan ended because its node fell back from a trial boot.
func IsTrialFallback(container string, exitCode int32, message string) bool {
	return container == "upgrade" && exitCode == TrialFallbackExitCode && strings.HasPrefix(strings.TrimSpace(message), TrialFallbackPrefix)
}

func setEnv(env []corev1.EnvVar, e corev1.EnvVar) []corev1.EnvVar {
	for i := range env {
		if env[i].Name == e.Name {
			env[i] = e
			return env
		}
	}
	return append(env, e)
}

// ParseOSTrial reads the trial boot settings of the OS plans: ELEMENTAL_OS_TRIAL (default true),
// ELEMENTAL_OS_TRIAL_TIMEOUT and ELEMENTAL_OS_TRIAL_STABLE (seconds; empty takes the defaults) and
// ELEMENTAL_OS_TRIAL_HEALTH (a health check for /bin/sh -c on the node; empty takes the default).
func ParseOSTrial(getenv func(string) string) (OSUpgrade, error) {
	o := OSUpgrade{Trial: true, TrialHealth: strings.TrimSpace(getenv("ELEMENTAL_OS_TRIAL_HEALTH"))}
	if v := strings.TrimSpace(getenv("ELEMENTAL_OS_TRIAL")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return OSUpgrade{}, fmt.Errorf("ELEMENTAL_OS_TRIAL=%q: %w", v, err)
		}
		o.Trial = enabled
	}
	for name, field := range map[string]*int{"ELEMENTAL_OS_TRIAL_TIMEOUT": &o.TrialTimeout, "ELEMENTAL_OS_TRIAL_STABLE": &o.TrialStable} {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return OSUpgrade{}, fmt.Errorf("%s=%q is not a positive number of seconds", name, v)
			}
			*field = n
		}
	}
	if o.TrialTimeout == 0 {
		o.TrialTimeout = DefaultTrialTimeout
	}
	if o.TrialStable == 0 {
		o.TrialStable = DefaultTrialStable
	}
	if err := o.Validate(); err != nil {
		return OSUpgrade{}, err
	}
	return o, nil
}

// ParseUncordonFallback reads ELEMENTAL_OS_TRIAL_UNCORDON_FALLBACK (default true): whether a node that fell back from
// its trial boot is made schedulable again once its upgrade job is stopped. A value that is not a boolean keeps the
// default and is returned as an error.
func ParseUncordonFallback(getenv func(string) string) (bool, error) {
	v := strings.TrimSpace(getenv(envTrialUncordonFallback))
	if v == "" {
		return true, nil
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		return true, fmt.Errorf("%s=%q: %w", envTrialUncordonFallback, v, err)
	}
	return enabled, nil
}
