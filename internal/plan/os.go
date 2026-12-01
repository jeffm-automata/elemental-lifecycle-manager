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
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"strconv"
	"text/template"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	osControlPlaneBaseName = "elemental-os-control-plane"
	osWorkerBaseName       = "elemental-os-worker"
	osUpgradeShell         = "/bin/sh"

	// onePassJobDeadline is the time a single node is given for the job that upgrades its OS and Kubernetes in one
	// pass. The job covers the staging of the Kubernetes binary, the drain (up to 15 minutes), the OS upgrade, the
	// reboot, the first start of the new Kubernetes version and the pod that confirms the result once the node is
	// back. Without a value the job gets the default of SUC, 900 seconds as its chart deploys it.
	onePassJobDeadline = 45 * time.Minute
)

//go:embed templates/os-upgrade.sh.tpl
var osUpgradeScriptTpl string

//go:embed templates/kubernetes-stage.sh.tpl
var kubernetesStageScriptTpl string

// OnePassAnnotation is set on the OS plans that also bring a node to the Kubernetes version it names.
const OnePassAnnotation = "lifecycle.suse.com/one-pass-kubernetes"

// osControlPlaneName returns the full plan name for the given version.
func osControlPlaneName(version string) string {
	return fmt.Sprintf("%s-%s", osControlPlaneBaseName, lifecyclev1alpha1.SanitizeVersion(version))
}

// osWorkerName returns the full plan name for the given version.
func osWorkerName(version string) string {
	return fmt.Sprintf("%s-%s", osWorkerBaseName, lifecyclev1alpha1.SanitizeVersion(version))
}

// OSControlPlane builds a SUC Plan for OS upgrades on control plane nodes.
func OSControlPlane(releaseName, osImage, osVersion, releaseVersion string, drain bool) (*upgradecattlev1.Plan, error) {
	script, err := parseUpgradeScript(osImage)
	if err != nil {
		return nil, fmt.Errorf("parsing OS upgrade script: %w", err)
	}

	p := basePlan(osControlPlaneName(osVersion), drain)
	p.Labels = map[string]string{
		lifecyclev1alpha1.ReleaseNameLabel:    releaseName,
		lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(releaseVersion),
	}
	p.Spec.Version = osVersion
	p.Spec.Concurrency = 1
	p.Spec.NodeSelector = &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      ControlPlaneLabel,
				Operator: metav1.LabelSelectorOpExists,
			},
		},
	}
	p.Spec.Upgrade = &upgradecattlev1.ContainerSpec{
		Image:   osImage,
		Command: []string{osUpgradeShell, "-c"},
		Args:    []string{script},
	}
	return p, nil
}

// OSWorker builds a SUC Plan for OS upgrades on worker nodes.
func OSWorker(releaseName, osImage, osVersion, releaseVersion string, drain bool) (*upgradecattlev1.Plan, error) {
	script, err := parseUpgradeScript(osImage)
	if err != nil {
		return nil, fmt.Errorf("parsing OS upgrade script: %w", err)
	}

	p := basePlan(osWorkerName(osVersion), drain)
	p.Labels = map[string]string{
		lifecyclev1alpha1.ReleaseNameLabel:    releaseName,
		lifecyclev1alpha1.ReleaseVersionLabel: lifecyclev1alpha1.SanitizeVersion(releaseVersion),
	}
	p.Spec.Version = osVersion
	p.Spec.Concurrency = 1
	p.Spec.NodeSelector = &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      ControlPlaneLabel,
				Operator: metav1.LabelSelectorOpDoesNotExist,
			},
		},
	}
	p.Spec.Upgrade = &upgradecattlev1.ContainerSpec{
		Image:   osImage,
		Command: []string{osUpgradeShell, "-c"},
		Args:    []string{script},
	}
	return p, nil
}

// OSControlPlaneOnePass builds a SUC Plan that upgrades the OS of the control plane nodes and, in the same job,
// brings them to the given Kubernetes version: a node is cordoned, drained and rebooted once for both.
//
// The plan differs from the one that OSControlPlane builds in two places. Its prepare step runs from the image of the
// Kubernetes upgrade and puts the new Kubernetes binary next to the running one, before the node is cordoned. Its
// upgrade step moves that binary into place after the OS upgrade has succeeded and right before the reboot, so that
// the node starts the new Kubernetes version on the new operating system.
func OSControlPlaneOnePass(releaseName, osImage, osVersion, releaseVersion, k8sVersion string, drain bool) (*upgradecattlev1.Plan, error) {
	p, err := OSControlPlane(releaseName, osImage, osVersion, releaseVersion, drain)
	if err != nil {
		return nil, err
	}

	if err := stageKubernetes(p, osImage, k8sVersion, false); err != nil {
		return nil, err
	}

	return p, nil
}

// OSWorkerOnePass is the same as OSControlPlaneOnePass for worker nodes. A worker node only takes the new Kubernetes
// version if all control plane nodes report it, so this plan must be created after the control plane nodes are done.
func OSWorkerOnePass(releaseName, osImage, osVersion, releaseVersion, k8sVersion string, drain bool) (*upgradecattlev1.Plan, error) {
	p, err := OSWorker(releaseName, osImage, osVersion, releaseVersion, drain)
	if err != nil {
		return nil, err
	}

	if err := stageKubernetes(p, osImage, k8sVersion, true); err != nil {
		return nil, err
	}

	return p, nil
}

// stageKubernetes turns an OS plan into one that upgrades the OS and Kubernetes of a node in one pass.
func stageKubernetes(p *upgradecattlev1.Plan, osImage, k8sVersion string, worker bool) error {
	stage, err := parseKubernetesStageScript(osImage, k8sVersion, worker)
	if err != nil {
		return fmt.Errorf("parsing Kubernetes stage script: %w", err)
	}

	upgradeScript, err := parseUpgradeScriptFor(osImage, true)
	if err != nil {
		return fmt.Errorf("parsing OS upgrade script: %w", err)
	}

	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[OnePassAnnotation] = k8sVersion
	p.Spec.JobActiveDeadlineSecs = new(int64(onePassJobDeadline.Seconds()))

	// The step writes next to the Kubernetes binary of the node, which SUC only lets the upgrade step do by default.
	p.Spec.Prepare = &upgradecattlev1.ContainerSpec{
		Image:           KubernetesUpgradeImage(k8sVersion),
		Command:         []string{osUpgradeShell, "-c"},
		Args:            []string{stage},
		SecurityContext: &corev1.SecurityContext{Privileged: new(true)},
	}
	p.Spec.Upgrade.Args = []string{upgradeScript}

	return nil
}

func parseKubernetesStageScript(osImage, k8sVersion string, worker bool) (string, error) {
	tmpl, err := template.New("kubernetes-stage").Parse(kubernetesStageScriptTpl)
	if err != nil {
		return "", fmt.Errorf("allocating template for Kubernetes stage script: %w", err)
	}

	data := struct {
		KubernetesVersion string
		OSImage           string
		Worker            bool
	}{
		KubernetesVersion: k8sVersion,
		OSImage:           osImage,
		Worker:            worker,
	}

	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("applying template for Kubernetes stage script: %w", err)
	}

	return out.String(), nil
}

func parseUpgradeScript(osImage string) (string, error) {
	return parseUpgradeScriptFor(osImage, false)
}

// parseUpgradeScriptFor returns the script of the upgrade step of an OS plan. With onePass the script also
// installs the Kubernetes binary that the prepare step of the plan has staged, before it reboots the node.
func parseUpgradeScriptFor(osImage string, onePass bool) (string, error) {
	ref, err := name.NewTag(osImage, name.WeakValidation)
	if err != nil {
		return "", fmt.Errorf("parsing OS image %q: %w", osImage, err)
	}

	tmpl, err := template.New("os-upgrade").Parse(osUpgradeScriptTpl)
	if err != nil {
		return "", fmt.Errorf("allocating template for OS upgrade script: %w", err)
	}

	// By default OS upgrade will be done by using the locally available OS image.
	// This functionality gives us the option to override that default
	// and pull the image from its remote instead.
	fetchRemote := func() bool {
		value, err := strconv.ParseBool(os.Getenv("E3CTL_FETCH_REMOTE"))
		return err == nil && value
	}

	data := struct {
		FetchRemote    bool
		OnePass        bool
		OSImageRepo    string
		OSImageVersion string
	}{
		FetchRemote:    fetchRemote(),
		OnePass:        onePass,
		OSImageRepo:    ref.Context().Name(),
		OSImageVersion: ref.TagStr(),
	}

	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("applying template for OS upgrade script: %w", err)
	}

	return out.String(), nil
}
