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
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

// C58: the OS plan upgrades with the tool's trial boot, and a node that fell back is reported and not upgraded again.
var _ = Describe("OS upgrade with a trial boot", func() {
	const (
		osImage  = "registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.3"
		previous = "registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.2"
		manifest = "oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8"
		node     = "e3p-l54-w1"

		deploymentFmt = `# self-generated content, do not edit

sourceOS:
    uri: oci://%s
disks:
    - partitions: []
`
		cmdlineFmt = "BOOT_IMAGE=/boot/vmlinuz root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/%d/snapshot console=ttyS0\n"
		stateFmt   = `{
  "state": "%s",
  "trialSnapshot": 3,
  "fallbackSnapshot": 2,
  "cause": "%s",
  "updated": "2026-12-25T20:00:00Z",
  "config": {
    "timeout": 900,
    "rootWait": 300,
    "stable": 60
  }
}
`
		toolHelpTrial = "--os-image value\n--trial\n--trial-timeout value\n--trial-health-command value\n--release-manifest value\n"
		toolHelpOld   = "--os-image value\n--local\n"
		// rebootWaitNone: the fake node does not go down, the step ends at once after it asked for the reboot.
		rebootWaitNone = "REBOOT_WAIT=0"
	)

	type fakeNode struct {
		host, bin, calls, cmdline, termination string
	}

	// newNode is a fake node running the given OS image from snapshot booted, with the boot assessment state given
	// (empty: none) and the tool of the OS image answering 'upgrade --help' with help.
	newNode := func(running string, booted int, state, help string) fakeNode {
		n := fakeNode{host: GinkgoT().TempDir(), bin: GinkgoT().TempDir(), calls: GinkgoT().TempDir()}
		Expect(os.MkdirAll(filepath.Join(n.host, "etc", "elemental"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(n.host, "run"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(n.host, "var", "lib", "elemental", "boot-assessment"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(n.host, "etc", "elemental", "deployment.yaml"), fmt.Appendf(nil, deploymentFmt, running), 0o444)).To(Succeed())
		if state != "" {
			Expect(os.WriteFile(filepath.Join(n.host, "var", "lib", "elemental", "boot-assessment", "state.json"), []byte(state), 0o644)).To(Succeed())
		}
		n.cmdline = filepath.Join(n.calls, "cmdline")
		Expect(os.WriteFile(n.cmdline, fmt.Appendf(nil, cmdlineFmt, booted), 0o644)).To(Succeed())
		n.termination = filepath.Join(n.calls, "termination-log")

		stubs := map[string]string{
			"upgrader": `printf '%s' "$1" > "$CALLS/upgrader"; printf '%s' "${ELEMENTAL_UPGRADE_RELEASE_MANIFEST:-}" > "$CALLS/upgrader-env"`,
			"chroot":   `printf '%s' "$*" > "$CALLS/chroot"`,
			// The tool of the OS image: only its help is asked in the container.
			"elemental3ctl": `[ "$1 $2" = "upgrade --help" ] && printf '%s' "$TOOL_HELP"`,
			// The upgrade on the host arms the trial as the tool does: the state names the new and the fallback snapshot.
			// C59: the step reads the node's retry request with kubectl on the host (TRIAL_RETRY is its answer).
			"nsenter": `case "$*" in "--target 1 --mount -- "*kubectl*) printf '%s\n' "$*" >> "$CALLS/kubectl"; printf '%s' "${TRIAL_RETRY:-}"; exit 0 ;; esac
for a in "$@"; do printf '%s\n' "$a"; done > "$CALLS/nsenter"
printf '%s' "${CONTAINERD_SOCK:-}" > "$CALLS/nsenter-sock"
[ -n "${NSENTER_FAILS:-}" ] && exit 1
printf '{\n  "state": "armed",\n  "trialSnapshot": 3,\n  "fallbackSnapshot": 2,\n  "updated": "x"\n}\n' > "$HOST/var/lib/elemental/boot-assessment/state.json"`,
			// The wait for the confirm: the boot assessment confirms while the step sleeps.
			"sleep": `[ -n "${CONFIRM_ON_SLEEP:-}" ] && sed -i 's/"state": "trial"/"state": "confirmed"/' "$HOST/var/lib/elemental/boot-assessment/state.json"; echo slept >> "$CALLS/sleep"`,
		}
		for name, body := range stubs {
			Expect(os.WriteFile(filepath.Join(n.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)).To(Succeed())
		}
		Expect(os.WriteFile(filepath.Join(n.calls, "help"), []byte(help), 0o644)).To(Succeed())
		return n
	}

	type outcome struct {
		output, upgrader, upgraderEnv, nsenter, termination string
		exitCode                                            int
		rebooted                                            bool
	}

	run := func(n fakeNode, script string, env ...string) outcome {
		help, err := os.ReadFile(filepath.Join(n.calls, "help"))
		Expect(err).ToNot(HaveOccurred())
		cmd := exec.Command(osUpgradeShell, "-c", script)
		cmd.Env = append([]string{
			"HOST=" + n.host,
			"CALLS=" + n.calls,
			rebootWaitNone,
			"TRIAL_CMDLINE=" + n.cmdline,
			"TERMINATION_LOG=" + n.termination,
			"TOOL_HELP=" + string(help),
			"SYSTEM_UPGRADE_NODE_NAME=" + node,
			"PATH=" + n.bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, env...)
		out, _ := cmd.CombinedOutput()

		read := func(name string) string {
			data, err := os.ReadFile(filepath.Join(n.calls, name))
			if err != nil {
				Expect(os.IsNotExist(err)).To(BeTrue())
			}
			return string(data)
		}
		chroot := read("chroot")
		return outcome{
			output: string(out), upgrader: read("upgrader"), upgraderEnv: read("upgrader-env"), nsenter: read("nsenter"),
			termination: read("termination-log"), exitCode: cmd.ProcessState.ExitCode(),
			rebooted: strings.HasPrefix(chroot, "/host systemd-run "),
		}
	}

	trialEnv := func(o OSUpgrade) []string {
		p, err := OSWorker("rel", osImage, "16.1-79.91-e3p.3", "1.37.2-42.1-e3p.8", true, 1)
		Expect(err).ToNot(HaveOccurred())
		o.Apply(p)
		env := make([]string, 0, len(p.Spec.Upgrade.Env))
		for _, e := range p.Spec.Upgrade.Env {
			env = append(env, e.Name+"="+e.Value)
		}
		return env
	}

	script := func() string {
		s, err := parseUpgradeScript(osImage)
		Expect(err).ToNot(HaveOccurred())
		return s
	}

	Describe("the plan", func() {
		It("passes the release manifest and the trial settings to the upgrade step", func() {
			p, err := OSControlPlane("rel", osImage, "16.1-79.91-e3p.3", "1.37.2-42.1-e3p.8", true)
			Expect(err).ToNot(HaveOccurred())
			OSUpgrade{ReleaseManifest: manifest, Trial: true}.Apply(p)
			Expect(p.Spec.Upgrade.Env).To(Equal([]corev1.EnvVar{
				{Name: "ELEMENTAL_UPGRADE_RELEASE_MANIFEST", Value: manifest},
				{Name: envTrial, Value: "true"},
				{Name: envTrialTimeout, Value: "900"},
				{Name: envTrialStable, Value: "60"},
			}))
			Expect(p.Spec.Prepare.Env).To(BeEmpty())

			By("replacing, not repeating, a setting given twice")
			OSUpgrade{Trial: true, TrialTimeout: 600, TrialStable: 30, TrialHealth: "exit 0"}.Apply(p)
			Expect(p.Spec.Upgrade.Env).To(ContainElement(corev1.EnvVar{Name: envTrialTimeout, Value: "600"}))
			Expect(p.Spec.Upgrade.Env).To(ContainElement(corev1.EnvVar{Name: "ELEMENTAL_OS_TRIAL_HEALTH", Value: "exit 0"}))
			Expect(p.Spec.Upgrade.Env).To(HaveLen(5))
		})

		It("leaves the plan as it was without a trial and without a release manifest", func() {
			p, err := OSWorker("rel", osImage, "16.1-79.91-e3p.3", "1.37.2-42.1-e3p.8", true, 1)
			Expect(err).ToNot(HaveOccurred())
			before := p.DeepCopy()
			OSUpgrade{TrialTimeout: 600}.Apply(p)
			Expect(p).To(Equal(before))

			OSUpgrade{ReleaseManifest: manifest}.Apply(p)
			Expect(p.Spec.Upgrade.Env).To(Equal([]corev1.EnvVar{{Name: "ELEMENTAL_UPGRADE_RELEASE_MANIFEST", Value: manifest}}))
		})

		It("names the release manifest as the release marker does", func() {
			Expect(ReleaseManifestURI("registry.example.com/e3p/rke2-manifest", "1.37.2-42.1-e3p.8")).To(Equal(manifest))
			Expect(ReleaseManifestURI("oci://registry.example.com/e3p/rke2-manifest", "1.37.2-42.1-e3p.8")).To(Equal(manifest))
			Expect(ReleaseManifestURI("", "1.37.2-42.1-e3p.8")).To(BeEmpty())
		})

		It("refuses trial settings that the tool refuses", func() {
			Expect(OSUpgrade{}.Validate()).To(Succeed())
			Expect(OSUpgrade{TrialTimeout: 60, TrialStable: 60}.Validate()).ToNot(Succeed())
			Expect(OSUpgrade{TrialTimeout: -1}.Validate()).ToNot(Succeed())
		})

		It("tells a fallback from any other failure of the upgrade step", func() {
			Expect(IsTrialFallback("upgrade", 3, TrialFallbackPrefix+" node x fell back")).To(BeTrue())
			Expect(IsTrialFallback("upgrade", 1, TrialFallbackPrefix+" node x fell back")).To(BeFalse())
			Expect(IsTrialFallback("upgrade", 3, "something else")).To(BeFalse())
			Expect(IsTrialFallback("drain", 3, TrialFallbackPrefix)).To(BeFalse())
		})
	})

	Describe("the upgrade step", func() {
		It("upgrades in the host's mount namespace with a trial boot and records the trial", func() {
			n := newNode(previous, 2, "", toolHelpTrial)
			o := run(n, script(), trialEnv(OSUpgrade{ReleaseManifest: manifest, Trial: true})...)

			Expect(o.rebooted).To(BeTrue(), o.output)
			Expect(o.upgrader).To(BeEmpty())
			args := strings.Split(strings.TrimSpace(o.nsenter), "\n")
			Expect(args[:7]).To(Equal([]string{"--target", "1", "--mount", "--uts", "--ipc", "--net", "--"}))
			Expect(args[7:10]).To(Equal([]string{"flock", "-w", "600"}))
			Expect(args).To(ContainElement("/var/lib/elemental/lcm-trial/elemental3ctl"))
			joined := strings.Join(args, " ")
			Expect(joined).To(ContainSubstring("upgrade --os-image " + osImage + " --trial --trial-timeout 900 --trial-stable 60 --trial-health-command "))
			Expect(joined).To(ContainSubstring(" --local --release-manifest " + manifest))
			Expect(joined).To(ContainSubstring("get node " + node + " -o jsonpath="))
			Expect(joined).To(ContainSubstring(`@.type=="Ready"`))
			Expect(os.ReadFile(filepath.Join(n.calls, "nsenter-sock"))).To(BeEquivalentTo("/run/k3s/containerd/containerd.sock"))

			Expect(os.ReadFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "elemental3ctl"))).To(BeEquivalentTo(
				"#!/bin/sh\n[ \"$1 $2\" = \"upgrade --help\" ] && printf '%s' \"$TOOL_HELP\"\n"))
			Expect(os.ReadFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "target"))).To(BeEquivalentTo(osImage + " 3\n"))
			Expect(o.output).To(ContainSubstring("Snapshot 3 is booted once on trial; snapshot 2 boots again if it does not become healthy."))
		})

		It("takes the health check of the plan when it names one", func() {
			n := newNode(previous, 2, "", toolHelpTrial)
			o := run(n, script(), trialEnv(OSUpgrade{Trial: true, TrialHealth: "test -e /run/healthy"})...)
			Expect(o.rebooted).To(BeTrue(), o.output)
			Expect(o.nsenter).To(ContainSubstring("--trial-health-command\ntest -e /run/healthy\n"))
			Expect(o.nsenter).ToNot(ContainSubstring("--release-manifest"))
		})

		It("does not reboot a node whose upgrade armed no trial", func() {
			n := newNode(previous, 2, "", toolHelpTrial)
			o := run(n, script(), append(trialEnv(OSUpgrade{Trial: true}), "NSENTER_FAILS=1")...)
			Expect(o.rebooted).To(BeFalse())
			Expect(o.exitCode).To(Equal(1))
			Expect(o.output).To(ContainSubstring("ERROR: the OS upgrade failed. The node is not rebooted."))
			Expect(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "target")).ToNot(BeAnExistingFile())
		})

		DescribeTable("upgrades as before, through the upgrader of the OS image, when no trial is possible",
			func(help, nodeName, why string, o OSUpgrade) {
				n := newNode(previous, 2, "", help)
				out := run(n, script(), append(trialEnv(o), "SYSTEM_UPGRADE_NODE_NAME="+nodeName)...)
				Expect(out.rebooted).To(BeTrue(), out.output)
				Expect(out.nsenter).To(BeEmpty())
				Expect(out.upgrader).To(Equal("registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.3"))
				Expect(out.upgraderEnv).To(Equal(o.ReleaseManifest), "the upgrader passes the release manifest on in the environment")
				if why != "" {
					Expect(out.output).To(ContainSubstring(why))
				}
			},
			Entry("the plan asks for none", toolHelpTrial, node, "", OSUpgrade{ReleaseManifest: manifest}),
			Entry("the tool of the OS image cannot boot on trial (a published OS image)", toolHelpOld, node,
				"cannot boot a snapshot on trial: upgrading without a trial boot", OSUpgrade{ReleaseManifest: manifest, Trial: true}),
			Entry("the node name cannot be put in the health check", toolHelpTrial, "bad name;reboot",
				"cannot be put in the health check of a trial boot", OSUpgrade{Trial: true}),
		)

		DescribeTable("reports a node that fell back and does not upgrade it again",
			func(state string, booted int, cause string) {
				n := newNode(previous, booted, state, toolHelpTrial)
				Expect(os.MkdirAll(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial"), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "target"), []byte(osImage+" 3\n"), 0o644)).To(Succeed())

				o := run(n, script(), trialEnv(OSUpgrade{ReleaseManifest: manifest, Trial: true})...)

				Expect(o.exitCode).To(Equal(TrialFallbackExitCode), o.output)
				Expect(o.rebooted).To(BeFalse())
				Expect(o.nsenter).To(BeEmpty())
				Expect(o.upgrader).To(BeEmpty())
				Expect(o.termination).To(HavePrefix(TrialFallbackPrefix + " node " + node + " fell back from the trial boot of OS image " + osImage +
					" (snapshot 3) to snapshot 2 in phase OS: " + cause))
				Expect(o.termination).To(HaveSuffix("The node runs its previous operating system and is not upgraded again; the upgrade stops here."))
				Expect(IsTrialFallback("upgrade", int32(o.exitCode), o.termination)).To(BeTrue())
			},
			Entry("the boot assessment finished the fallback",
				fmt.Sprintf(stateFmt, "rolled-back", "the health check did not pass within 900 s: exit status 1"), 2,
				"the health check did not pass within 900 s: exit status 1"),
			Entry("the fallback runs and its assessment has not finished it yet",
				fmt.Sprintf(stateFmt, "trial", ""), 2, "the boot assessment recorded no cause"),
		)

		DescribeTable("upgrades a node whose record of a trial does not match",
			func(record, state string, booted int) {
				n := newNode(previous, booted, state, toolHelpTrial)
				Expect(os.MkdirAll(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial"), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "target"), []byte(record), 0o644)).To(Succeed())
				o := run(n, script(), trialEnv(OSUpgrade{Trial: true})...)
				Expect(o.exitCode).ToNot(Equal(TrialFallbackExitCode), o.output)
				Expect(o.rebooted).To(BeTrue(), o.output)
				Expect(o.nsenter).To(ContainSubstring("--trial\n"))
			},
			Entry("a fallback from another OS image (an earlier target)", previous+" 3\n",
				fmt.Sprintf(stateFmt, "rolled-back", "x"), 2),
			Entry("a fallback of another trial snapshot", osImage+" 5\n", fmt.Sprintf(stateFmt, "rolled-back", "x"), 2),
			Entry("a trial that was confirmed (the record of an earlier upgrade)", osImage+" 3\n", fmt.Sprintf(stateFmt, "confirmed", ""), 3),
		)

		// C59: a retry on request. The Lifecycle Manager writes the Release's retry request into the node's annotation;
		// the step of a node that fell back takes each request once and upgrades it again with a new trial boot.
		Describe("a retry of a fallen-back node on request", func() {
			fellBack := func() fakeNode {
				n := newNode(previous, 2, fmt.Sprintf(stateFmt, "rolled-back", "the health check did not hold"), toolHelpTrial)
				Expect(os.MkdirAll(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial"), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "target"), []byte(osImage+" 3\n"), 0o644)).To(Succeed())
				return n
			}
			retried := func(n fakeNode) string {
				data, _ := os.ReadFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "retried"))
				return string(data)
			}

			It("upgrades the node again with a new trial boot when it carries a request it has not taken", func() {
				n := fellBack()
				o := run(n, script(), append(trialEnv(OSUpgrade{Trial: true}), "TRIAL_RETRY=2026-12-26T02:00:00Z")...)
				Expect(o.exitCode).ToNot(Equal(TrialFallbackExitCode), o.output)
				Expect(o.output).To(ContainSubstring("The upgrade is tried again on request (2026-12-26T02:00:00Z), with a new trial boot."))
				Expect(o.nsenter).To(ContainSubstring("--trial\n"))
				Expect(o.rebooted).To(BeTrue(), o.output)
				Expect(retried(n)).To(Equal("2026-12-26T02:00:00Z"))
				Expect(o.termination).To(BeEmpty())

				kubectl, err := os.ReadFile(filepath.Join(n.calls, "kubectl"))
				Expect(err).ToNot(HaveOccurred())
				Expect(string(kubectl)).To(ContainSubstring("--target 1 --mount -- /var/lib/rancher/rke2/bin/kubectl --kubeconfig /var/lib/rancher/rke2/agent/kubelet.kubeconfig"))
				Expect(string(kubectl)).To(ContainSubstring("get node " + node + " -o jsonpath={.metadata.annotations.lifecycle\\.suse\\.com/trial-retry}"))
			})

			It("does not take the same request twice: a second fallback after the retry stops the upgrade again", func() {
				n := fellBack()
				Expect(os.WriteFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "retried"), []byte("2026-12-26T02:00:00Z"), 0o644)).To(Succeed())
				o := run(n, script(), append(trialEnv(OSUpgrade{Trial: true}), "TRIAL_RETRY=2026-12-26T02:00:00Z")...)
				Expect(o.exitCode).To(Equal(TrialFallbackExitCode), o.output)
				Expect(o.nsenter).To(BeEmpty())
				Expect(o.rebooted).To(BeFalse())
			})

			It("does not upgrade a node without a request", func() {
				n := fellBack()
				o := run(n, script(), trialEnv(OSUpgrade{Trial: true})...)
				Expect(o.exitCode).To(Equal(TrialFallbackExitCode), o.output)
				Expect(retried(n)).To(BeEmpty())
			})

			It("does not retry while the fallback boot has not finished its assessment", func() {
				n := newNode(previous, 2, fmt.Sprintf(stateFmt, "trial", ""), toolHelpTrial)
				Expect(os.MkdirAll(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial"), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(n.host, "var", "lib", "elemental", "lcm-trial", "target"), []byte(osImage+" 3\n"), 0o644)).To(Succeed())
				o := run(n, script(), append(trialEnv(OSUpgrade{Trial: true}), "TRIAL_RETRY=2026-12-26T02:00:00Z")...)
				Expect(o.exitCode).To(Equal(TrialFallbackExitCode), o.output)
				Expect(filepath.Join(n.calls, "kubectl")).ToNot(BeAnExistingFile())
			})
		})

		It("waits on a node that runs the target on trial until its boot assessment confirms it", func() {
			n := newNode(osImage, 3, fmt.Sprintf(stateFmt, "trial", ""), toolHelpTrial)
			o := run(n, script(), append(trialEnv(OSUpgrade{Trial: true}), "TRIAL_POLL=10", "CONFIRM_ON_SLEEP=1")...)
			Expect(o.exitCode).To(Equal(0), o.output)
			Expect(o.output).To(ContainSubstring("The node runs OS image 16.1-79.91-e3p.3 on trial (snapshot 3). Waiting until its boot assessment confirms it."))
			Expect(o.output).To(ContainSubstring("The trial boot of OS image 16.1-79.91-e3p.3 has ended: confirmed."))
			Expect(o.nsenter).To(BeEmpty())
			Expect(o.rebooted).To(BeFalse())
		})

		It("fails on a node whose trial is not confirmed in time, without upgrading or rebooting it", func() {
			n := newNode(osImage, 3, fmt.Sprintf(stateFmt, "trial", ""), toolHelpTrial)
			o := run(n, script(), append(trialEnv(OSUpgrade{Trial: true, TrialTimeout: 100, TrialStable: 10}), "TRIAL_POLL=200")...)
			Expect(o.exitCode).To(Equal(1), o.output)
			Expect(o.output).To(ContainSubstring("ERROR: the trial boot of OS image 16.1-79.91-e3p.3 is not confirmed after 400 seconds."))
			Expect(o.rebooted).To(BeFalse())
		})

		It("does not wait on a node on the target without a pending trial", func() {
			n := newNode(osImage, 3, fmt.Sprintf(stateFmt, "confirmed", ""), toolHelpTrial)
			o := run(n, script(), trialEnv(OSUpgrade{Trial: true})...)
			Expect(o.exitCode).To(Equal(0), o.output)
			Expect(o.output).ToNot(ContainSubstring("Waiting until its boot assessment confirms it"))
			Expect(filepath.Join(n.calls, "sleep")).ToNot(BeAnExistingFile())
		})
	})
})

var _ = Describe("The trial boot settings of the Lifecycle Manager", func() {
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}

	It("upgrades with a trial boot by default", func() {
		Expect(ParseOSTrial(env(nil))).To(Equal(OSUpgrade{Trial: true, TrialTimeout: DefaultTrialTimeout, TrialStable: DefaultTrialStable}))
	})

	It("makes a fallen-back node schedulable again by default (C59)", func() {
		Expect(ParseUncordonFallback(env(nil))).To(BeTrue())
		Expect(ParseUncordonFallback(env(map[string]string{envTrialUncordonFallback: "false"}))).To(BeFalse())
		enabled, err := ParseUncordonFallback(env(map[string]string{envTrialUncordonFallback: "maybe"}))
		Expect(err).To(HaveOccurred())
		Expect(enabled).To(BeTrue())
	})

	It("takes the chart's values", func() {
		Expect(ParseOSTrial(env(map[string]string{
			envTrial: "false", envTrialTimeout: "600", envTrialStable: "30", "ELEMENTAL_OS_TRIAL_HEALTH": " test -e /x ",
		}))).To(Equal(OSUpgrade{Trial: false, TrialTimeout: 600, TrialStable: 30, TrialHealth: "test -e /x"}))
	})

	DescribeTable("refuses settings it cannot use",
		func(values map[string]string) {
			_, err := ParseOSTrial(env(values))
			Expect(err).To(HaveOccurred())
		},
		Entry("not a boolean", map[string]string{"ELEMENTAL_OS_TRIAL": "maybe"}),
		Entry("not a number", map[string]string{envTrialTimeout: "15m"}),
		Entry("not positive", map[string]string{envTrialStable: "0"}),
		Entry("stable not shorter than the timeout", map[string]string{envTrialTimeout: "60", envTrialStable: "60"}),
	)
})
