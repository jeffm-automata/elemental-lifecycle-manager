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
	"strconv"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/utils/ptr"
)

var _ = Describe("OS plans that upgrade Kubernetes in the same pass", func() {
	const (
		releaseName    = "test-release"
		releaseVersion = "0.6.0"
		osImage        = "registry.example.com/elemental-os:1.2.3"
		osVersion      = "1.2.3"
		k8sVersion     = "v1.37.2+rke2r1"
		binPath        = "/opt/rke2/bin/rke2"
		oldBinary      = "#!/bin/sh\necho 'rke2 version v1.37.1+rke2r1 (old)'\n"
		newBinary      = "#!/bin/sh\necho 'rke2 version v1.37.2+rke2r1 (new)'\n"
		ociDeployment  = "sourceOS:\n    uri: oci://%s\n"
		// rebootWaitTail is how the upgrade step of every OS plan ends after it has asked for the reboot.
		rebootWaitTail = "# This step must not report success: the job is done when a later pod finds the node on the target operating\n" +
			"# system, which it can only do once the node is back and ready. A step that ended here before the node went\n" +
			"# down would let the next node be taken out while this one is still restarting.\n" +
			"sleep \"${REBOOT_WAIT:-900}\" || true\n" +
			"echo \"ERROR: the node was asked to reboot but is still up after ${REBOOT_WAIT:-900} seconds.\"\n" +
			"exit 1\n"
	)

	Describe("Plans", func() {
		It("keep everything of the OS plans but the prepare step and the upgrade script", func() {
			plain, err := OSControlPlane(releaseName, osImage, osVersion, releaseVersion, true)
			Expect(err).ToNot(HaveOccurred())
			onePass, err := OSControlPlaneOnePass(releaseName, osImage, osVersion, releaseVersion, k8sVersion, true)
			Expect(err).ToNot(HaveOccurred())

			Expect(onePass.Name).To(Equal(plain.Name))
			Expect(onePass.Labels).To(Equal(plain.Labels))
			Expect(onePass.Spec.Version).To(Equal(plain.Spec.Version))
			Expect(onePass.Spec.Concurrency).To(Equal(int64(1)))
			Expect(onePass.Spec.NodeSelector).To(Equal(plain.Spec.NodeSelector))
			Expect(onePass.Spec.Drain).To(Equal(plain.Spec.Drain))
			Expect(onePass.Spec.JobActiveDeadlineSecs).To(Equal(plain.Spec.JobActiveDeadlineSecs))
			Expect(onePass.Spec.Upgrade.Image).To(Equal(osImage))
			Expect(onePass.Annotations).To(HaveKeyWithValue(OnePassAnnotation, k8sVersion))
			Expect(plain.Annotations).ToNot(HaveKey(OnePassAnnotation))
		})

		It("stage the Kubernetes binary from the image of the Kubernetes upgrade before the node is drained", func() {
			cp, err := OSControlPlaneOnePass(releaseName, osImage, osVersion, releaseVersion, k8sVersion, true)
			Expect(err).ToNot(HaveOccurred())

			Expect(cp.Spec.Prepare).ToNot(BeNil())
			// SUC would otherwise tag the image with the version of the plan, which is the OS version.
			Expect(cp.Spec.Prepare.Image).To(Equal("rancher/rke2-upgrade:v1.37.2-rke2r1"))
			Expect(cp.Spec.Prepare.Command).To(Equal([]string{osUpgradeShell, "-c"}))
			Expect(cp.Spec.Prepare.SecurityContext).ToNot(BeNil())
			Expect(ptr.Deref(cp.Spec.Prepare.SecurityContext.Privileged, false)).To(BeTrue())

			stage := cp.Spec.Prepare.Args[0]
			Expect(stage).To(ContainSubstring(`KUBERNETES_VERSION="v1.37.2+rke2r1"`))
			Expect(stage).To(ContainSubstring(`OS_IMAGE="` + osImage + `"`))
			Expect(stage).ToNot(ContainSubstring("upgrader"))
			Expect(stage).ToNot(ContainSubstring("host reboot"))
			Expect(stage).ToNot(ContainSubstring("kill"))
			Expect(stage).ToNot(ContainSubstring("get nodes"))

			Expect(cp.Spec.Upgrade.Args).To(HaveLen(1))
			script := cp.Spec.Upgrade.Args[0]
			Expect(script).To(ContainSubstring(`if ! upgrader "$INCOMING"; then`))
			Expect(script).To(ContainSubstring("if ! install_staged_kubernetes; then"))
			// The binary is installed after the OS upgrade and before the reboot, and nothing follows the reboot but the wait.
			Expect(strings.Index(script, `if ! upgrader "$INCOMING"`)).To(BeNumerically("<", strings.Index(script, "if ! install_staged_kubernetes")))
			Expect(strings.Index(script, "if ! install_staged_kubernetes")).To(BeNumerically("<", strings.Index(script, "\nreboot_node\n")))
			Expect(script).To(HaveSuffix("exit 1\n"))
		})

		It("make a worker node look at the control plane nodes before it stages anything", func() {
			worker, err := OSWorkerOnePass(releaseName, osImage, osVersion, releaseVersion, k8sVersion, true, 2)
			Expect(err).ToNot(HaveOccurred())

			Expect(worker.Name).To(Equal("elemental-os-worker-1-2-3"))
			Expect(worker.Spec.Concurrency).To(Equal(int64(2)))
			Expect(worker.Spec.Prepare.Image).To(Equal("rancher/rke2-upgrade:v1.37.2-rke2r1"))
			Expect(worker.Spec.Prepare.Args[0]).To(ContainSubstring("get nodes --selector='node-role.kubernetes.io/control-plane'"))
		})

		It("leave Kubernetes out of the script of the plans without the option", func() {
			plain, err := parseUpgradeScript(osImage)
			Expect(err).ToNot(HaveOccurred())
			Expect(plain).ToNot(ContainSubstring("staged"))
			Expect(plain).ToNot(ContainSubstring("KUBERNETES_MARKER"))
			// The reboot is the same in both (R3FIX2): through the unit that stops Kubernetes first, and the step does not
			// report success after it has asked for the reboot.
			Expect(plain).To(ContainSubstring("upgrader \"$INCOMING\"; then\n"))
			Expect(plain).To(HaveSuffix("reboot_node\n\n" + rebootWaitTail))
		})
	})

	// A fake node: the rke2 binary in use, optionally the deployment file that says which OS image runs.
	newHost := func(deployment string) string {
		host := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(host, "opt", "rke2", "bin"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(host, "opt", "rke2", "lib", "systemd", "system"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(host, "etc", "elemental"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(host, binPath), []byte(oldBinary), 0o755)).To(Succeed())
		if deployment != "" {
			Expect(os.WriteFile(filepath.Join(host, "etc", "elemental", "deployment.yaml"), []byte(deployment), 0o444)).To(Succeed())
		}
		return host
	}

	read := func(path string) string {
		content, err := os.ReadFile(path)
		if err != nil {
			Expect(os.IsNotExist(err)).To(BeTrue())
			return ""
		}
		return string(content)
	}

	// runStage runs the prepare step against the fake node. controlPlaneVersions is what kubectl prints for the control plane nodes.
	runStage := func(host, binary string, worker bool, controlPlaneVersions string) (string, error) {
		script, err := parseKubernetesStageScript(osImage, k8sVersion, worker)
		Expect(err).ToNot(HaveOccurred())

		tools := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(tools, "rke2-new"), []byte(binary), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tools, "kubectl"), []byte("#!/bin/sh\nprintf '"+controlPlaneVersions+"'\n"), 0o755)).To(Succeed())

		cmd := exec.Command(osUpgradeShell, "-c", script)
		cmd.Env = []string{
			"HOST=" + host,
			"NEW_BINARY=" + filepath.Join(tools, "rke2-new"),
			"RKE2_BIN_PATH=" + binPath,
			"KUBECTL=" + filepath.Join(tools, "kubectl"),
			"PATH=" + os.Getenv("PATH"),
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// systemdRunFails, when not empty, makes the fake chroot fail to start a transient systemd unit.
	var systemdRunFails string
	// lastChrootCalls holds the calls of chroot that the last run of the upgrade step made, one per line.
	var lastChrootCalls string
	BeforeEach(func() { systemdRunFails, lastChrootCalls = "", "" })

	// askedToReboot says whether the recorded calls of chroot ask the node to reboot: through the transient unit that stops
	// Kubernetes first, or directly.
	askedToReboot := func(calls string) bool {
		for call := range strings.SplitSeq(calls, "\n") {
			if call == "/host reboot" || strings.HasPrefix(call, "/host systemd-run ") {
				return true
			}
		}
		return false
	}

	// runUpgradeWith runs the upgrade step against the fake node and reports whether the OS upgrade ran and whether the
	// node was asked to reboot. With goesDown the reboot ends the step, as it does on a node: the step is killed.
	runUpgradeWith := func(host string, upgraderFails, goesDown bool) (output string, upgraded, rebooted bool, err error) {
		script, parseErr := parseUpgradeScriptFor(osImage, true)
		Expect(parseErr).ToNot(HaveOccurred())

		bin := GinkgoT().TempDir()
		calls := GinkgoT().TempDir()
		upgrader := "#!/bin/sh\nprintf '%s' \"$1\" > \"$CALLS/upgrader\"\n"
		if upgraderFails {
			upgrader += "exit 1\n"
		}
		// Every call is recorded on a line of its own. The node is asked to reboot either through the systemd unit that
		// stops Kubernetes first or, when that unit cannot be started, directly.
		chroot := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CALLS/chroot\"\n" +
			"if [ \"$2\" = systemd-run ] && [ -n \"$SYSTEMD_RUN_FAILS\" ]; then exit 1; fi\n"
		if goesDown {
			// A step that ends with the reboot request is run in place of its shell: there is no step left to end,
			// the exit status of the request is the result of the step.
			chroot += "[ \"$PPID\" = \"$TEST_PID\" ] || kill -KILL $PPID\n"
		}
		Expect(os.WriteFile(filepath.Join(bin, "upgrader"), []byte(upgrader), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(bin, "chroot"), []byte(chroot), 0o755)).To(Succeed())

		cmd := exec.Command(osUpgradeShell, "-c", script)
		cmd.Env = []string{
			"HOST=" + host,
			"CALLS=" + calls,
			"REBOOT_WAIT=1",
			"TEST_PID=" + strconv.Itoa(os.Getpid()),
			"SYSTEMD_RUN_FAILS=" + systemdRunFails,
			"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		}
		out, err := cmd.CombinedOutput()

		lastChrootCalls = read(filepath.Join(calls, "chroot"))
		return string(out), read(filepath.Join(calls, "upgrader")) == osImage, askedToReboot(lastChrootCalls), err
	}

	runUpgrade := func(host string, upgraderFails bool) (output string, upgraded, rebooted bool, err error) {
		return runUpgradeWith(host, upgraderFails, true)
	}

	// endedByReboot is how a step ends that has rebooted its node: it is killed, it does not exit.
	endedByReboot := func(err error) bool {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			return false
		}
		status, ok := exitErr.Sys().(syscall.WaitStatus)
		return ok && status.Signaled()
	}

	Describe("Prepare step", func() {
		DescribeTable("finds the binary of the running rke2 process",
			func(cmdline string) {
				host := newHost("")
				Expect(os.MkdirAll(filepath.Join(host, "proc", "4242"), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(host, "proc", "4242", "cmdline"), []byte(cmdline), 0o444)).To(Succeed())

				script, err := parseKubernetesStageScript(osImage, k8sVersion, false)
				Expect(err).ToNot(HaveOccurred())

				// The process list as the image of the Kubernetes upgrade prints it: the PID comes first.
				tools := GinkgoT().TempDir()
				ps := "#!/bin/sh\necho 'PID   USER     TIME  COMMAND'\necho '    1 root      0:03 /usr/lib/systemd/systemd'\necho ' 4242 root      1:07 /opt/rke2/bin/rke2 server'\n"
				Expect(os.WriteFile(filepath.Join(tools, "ps"), []byte(ps), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(tools, "rke2-new"), []byte(newBinary), 0o755)).To(Succeed())

				cmd := exec.Command(osUpgradeShell, "-c", script)
				cmd.Env = []string{
					"HOST=" + host,
					"NEW_BINARY=" + filepath.Join(tools, "rke2-new"),
					"PATH=" + tools + string(os.PathListSeparator) + os.Getenv("PATH"),
				}
				out, err := cmd.CombinedOutput()
				Expect(err).ToNot(HaveOccurred(), string(out))

				Expect(read(filepath.Join(host, binPath+".elemental-staged"))).To(Equal(newBinary))
				Expect(read(filepath.Join(host, "run", "elemental-onepass"))).To(HavePrefix("/opt/rke2/bin/rke2 "))
			},
			// rke2 rewrites its command line to one string, padded with NUL bytes.
			Entry("when the command line is one string", "/opt/rke2/bin/rke2 server\x00\x00\x00\x00"),
			Entry("when the arguments of the command line are separated by NUL bytes", "/opt/rke2/bin/rke2\x00server\x00"),
		)

		It("puts the new binary next to the one in use and changes nothing else", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
			Expect(read(filepath.Join(host, binPath+".elemental-staged"))).To(Equal(newBinary))
			Expect(read(filepath.Join(host, "run", "elemental-onepass"))).To(Equal(fmt.Sprintf("/opt/rke2/bin/rke2 %d v1.37.2+rke2r1\n", len(newBinary))))
			Expect(out).To(ContainSubstring("is staged"))
		})

		It("stages nothing on a node that has the binary already, and removes what an earlier attempt left", func() {
			host := newHost("")
			Expect(os.WriteFile(filepath.Join(host, binPath+".elemental-staged"), []byte("stale"), 0o755)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(host, "run"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(host, "run", "elemental-onepass"), []byte("stale\n"), 0o644)).To(Succeed())

			out, err := runStage(host, oldBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			Expect(out).To(ContainSubstring("Nothing is staged"))
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())
		})

		// Changed with the hardening: this step used to fail on such a node, which also kept the node from its OS
		// upgrade for ever. Without the option the node gets its OS upgrade, so it does with it.
		It("stages nothing on a node that has a newer version, and does not fail: the node still gets its OS upgrade", func() {
			host := newHost("")
			out, err := runStage(host, "#!/bin/sh\necho 'rke2 version v1.36.9+rke2r1 (older)'\n", false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(out).To(ContainSubstring("newer rke2"))
			Expect(out).To(ContainSubstring("Nothing is staged"))
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
		})

		It("stages on a worker node when all control plane nodes report the target version", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, true, `v1.37.2+rke2r1\nv1.37.2+rke2r1\nv1.37.2+rke2r1\n`)
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(read(filepath.Join(host, binPath+".elemental-staged"))).To(Equal(newBinary))
		})

		It("stages nothing on a worker node while a control plane node reports another version", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, true, `v1.37.2+rke2r1\nv1.37.1+rke2r1\nv1.37.2+rke2r1\n`)
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(out).To(ContainSubstring("Nothing is staged"))
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())
		})
	})

	Describe("Upgrade step", func() {
		It("installs the staged binary after the OS upgrade and before the reboot, and keeps the one it replaces", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())

			Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
			Expect(read(filepath.Join(host, binPath+".elemental-previous"))).To(Equal(oldBinary))
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())
			Expect(read(filepath.Join(host, "opt", "rke2", "lib", "systemd", "system", "rke2-server.env"))).To(ContainSubstring("HOME=/root"))
			Expect(out).To(ContainSubstring("Kubernetes v1.37.2+rke2r1 is installed"))
		})

		// Seen in the lab (the proof of 1.37.2-30.1-e3p.6): the OS upgrade labels the files of the Kubernetes directory by
		// their names, the staged file as an ordinary program, and rke2 then ran outside its SELinux domain on every node.
		Context("on a node with SELinux", func() {
			var host, calls string

			// A chcon that records its call and the binary that was in place when it ran.
			fakeChcon := func(exit int) string {
				dir := GinkgoT().TempDir()
				script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$*\" > %q\ncat %q > %q\nexit %d\n",
					filepath.Join(calls, "chcon"), filepath.Join(host, binPath), filepath.Join(calls, "binary-at-chcon"), exit)
				Expect(os.WriteFile(filepath.Join(dir, "chcon"), []byte(script), 0o755)).To(Succeed())
				return dir
			}

			BeforeEach(func() {
				host = newHost("")
				calls = GinkgoT().TempDir()
				Expect(os.MkdirAll(filepath.Join(host, "sys", "fs", "selinux"), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(host, "sys", "fs", "selinux", "enforce"), []byte("1"), 0o444)).To(Succeed())
				out, err := runStage(host, newBinary, false, "")
				Expect(err).ToNot(HaveOccurred(), out)
			})

			It("gives the staged binary the label of the binary it replaces, after the OS upgrade and before it is put in place", func() {
				GinkgoT().Setenv("PATH", fakeChcon(0)+string(os.PathListSeparator)+os.Getenv("PATH"))

				out, upgraded, rebooted, err := runUpgrade(host, false)
				Expect(endedByReboot(err)).To(BeTrue(), out)
				Expect(upgraded).To(BeTrue())
				Expect(rebooted).To(BeTrue())

				Expect(read(filepath.Join(calls, "chcon"))).To(Equal(
					"--reference=" + filepath.Join(host, binPath) + " " + filepath.Join(host, binPath+".elemental-staged")))
				Expect(read(filepath.Join(calls, "binary-at-chcon"))).To(Equal(oldBinary))
				Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
			})

			It("does not put the binary in place and does not reboot when the label cannot be set", func() {
				GinkgoT().Setenv("PATH", fakeChcon(1)+string(os.PathListSeparator)+os.Getenv("PATH"))

				out, _, rebooted, err := runUpgrade(host, false)
				Expect(err).To(HaveOccurred(), out)
				Expect(endedByReboot(err)).To(BeFalse())
				Expect(rebooted).To(BeFalse())
				Expect(out).To(ContainSubstring("could not be given the SELinux label"))
				Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
				Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			})
		})

		It("reboots a node on which nothing is staged without touching its Kubernetes binary", func() {
			host := newHost("")
			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
			Expect(filepath.Join(host, binPath+".elemental-previous")).ToNot(BeAnExistingFile())
		})

		// R3FIX: a plain reboot left the API server of a control plane node in the endpoints of the kubernetes Service for
		// 10 to 36 seconds while the node went down. The node is now rebooted by a transient unit on the host that stops
		// Kubernetes in order first (stop-kubernetes-and-reboot.sh).
		It("reboots the node through a transient systemd unit that stops Kubernetes first", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(read(filepath.Join(host, "run", "elemental-upgrade-reboot.sh"))).To(Equal(stopAndRebootScript))
			Expect(out).ToNot(ContainSubstring("rebooted directly"))
		})

		It("starts the unit with the script it has written, and does not reboot the node directly as well", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			script, err := parseUpgradeScriptFor(osImage, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(script).To(ContainSubstring("<<'ELEMENTAL_STOP_AND_REBOOT'\n" + stopAndRebootScript + "ELEMENTAL_STOP_AND_REBOOT\n"))
			Expect(stopAndRebootScript).ToNot(ContainSubstring("\nELEMENTAL_STOP_AND_REBOOT\n"))

			out, _, _, err = runUpgradeWith(host, false, false)
			Expect(err).To(HaveOccurred(), out)
			Expect(out).To(ContainSubstring("rebooted by the systemd unit elemental-upgrade-reboot"))
			Expect(lastChrootCalls).To(Equal("/host systemd-run --quiet --no-block --collect --unit=elemental-upgrade-reboot " +
				"--description=Elemental upgrade: stop Kubernetes and reboot /bin/sh /run/elemental-upgrade-reboot.sh\n"))
			Expect(out).To(ContainSubstring("is still up after 1 seconds"))
		})

		It("reboots the node directly when the transient unit cannot be started", func() {
			systemdRunFails = "1"
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			out, upgraded, rebooted, err := runUpgradeWith(host, false, false)
			Expect(err).To(HaveOccurred(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(out).To(ContainSubstring("The node is rebooted directly"))
			Expect(lastChrootCalls).To(HaveSuffix("\n/host reboot\n"))
			Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
		})

		It("reboots the node directly when the script cannot be written to the host", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			// A directory where the script should go: it cannot be written.
			Expect(os.MkdirAll(filepath.Join(host, "run", "elemental-upgrade-reboot.sh"), 0o755)).To(Succeed())

			out, _, rebooted, err := runUpgradeWith(host, false, false)
			Expect(err).To(HaveOccurred(), out)
			Expect(rebooted).To(BeTrue())
			Expect(out).To(ContainSubstring("The node is rebooted directly"))
			Expect(lastChrootCalls).To(Equal("/host reboot\n"))
		})

		// The job of a node must not complete before the node is back: SUC would make the node schedulable and
		// take the next control plane node out while this one is still restarting.
		It("never reports success after it has asked for the reboot, also when the step outlives the request", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			out, upgraded, rebooted, err := runUpgradeWith(host, false, false)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(err).To(HaveOccurred(), out)
			Expect(endedByReboot(err)).To(BeFalse())
			Expect(out).To(ContainSubstring("is still up after 1 seconds"))
		})

		It("does not touch the Kubernetes binary, does not reboot and leaves nothing staged when the OS upgrade fails", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			out, upgraded, rebooted, err := runUpgrade(host, true)
			Expect(err).To(HaveOccurred(), out)
			Expect(endedByReboot(err)).To(BeFalse())
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeFalse())
			Expect(out).To(ContainSubstring("the OS upgrade failed"))
			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
			Expect(filepath.Join(host, binPath+".elemental-previous")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())
		})

		It("upgrades the node in one pass on the attempt that follows a failed OS upgrade", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			out, _, rebooted, err := runUpgrade(host, true)
			Expect(err).To(HaveOccurred(), out)
			Expect(rebooted).To(BeFalse())

			// The next pod of the job: prepare step, then upgrade step.
			out, err = runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
			Expect(read(filepath.Join(host, binPath+".elemental-previous"))).To(Equal(oldBinary))
		})

		It("fails without a reboot when the staged binary is gone or was changed, and leaves nothing staged", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(os.WriteFile(filepath.Join(host, binPath+".elemental-staged"), []byte("something else"), 0o755)).To(Succeed())

			out, _, rebooted, err := runUpgrade(host, false)
			Expect(err).To(HaveOccurred(), out)
			Expect(rebooted).To(BeFalse())
			Expect(out).To(ContainSubstring("is not the one that was staged"))
			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())

			out, err = runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(os.Remove(filepath.Join(host, binPath+".elemental-staged"))).To(Succeed())
			out, _, rebooted, err = runUpgrade(host, false)
			Expect(err).To(HaveOccurred(), out)
			Expect(rebooted).To(BeFalse())
			Expect(out).To(ContainSubstring("is missing"))
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())

			// The attempt after it stages again and upgrades the node in one pass.
			out, err = runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			out, _, rebooted, err = runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(rebooted).To(BeTrue())
			Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
		})

		It("leaves the binary in use as it is and does not reboot when the binary cannot be replaced", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			// The installation cannot be completed: the environment file of the unit cannot be written.
			Expect(os.MkdirAll(filepath.Join(host, "opt", "rke2", "lib", "systemd", "system", "rke2-server.env"), 0o755)).To(Succeed())

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(err).To(HaveOccurred(), out)
			Expect(endedByReboot(err)).To(BeFalse())
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeFalse())
			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
			Expect(filepath.Join(host, binPath+".elemental-previous")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())
		})

		// The pod was lost between the installation of the binary and the reboot, or the node came back on its
		// previous snapshot: the previous operating system with the binary of the release already in place.
		It("upgrades the OS again and keeps the binaries as they are on a node that has the new binary but not the new OS", func() {
			host := newHost("")
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			out, _, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(rebooted).To(BeTrue())

			// The node is on the previous OS (no deployment file names the target image) with the new binary.
			out, err = runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(out).To(ContainSubstring("Nothing is staged"))

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(endedByReboot(err)).To(BeTrue(), out)
			Expect(upgraded).To(BeTrue())
			Expect(rebooted).To(BeTrue())
			Expect(out).To(ContainSubstring("No Kubernetes binary is staged"))
			Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
			// The binary of before the upgrade is still the one that is kept.
			Expect(read(filepath.Join(host, binPath+".elemental-previous"))).To(Equal(oldBinary))
		})

		It("confirms a node that is back on the target OS with the new binary: nothing staged, no upgrade, no reboot, success", func() {
			host := newHost(fmt.Sprintf(ociDeployment, osImage))
			Expect(os.WriteFile(filepath.Join(host, binPath), []byte(newBinary), 0o755)).To(Succeed())

			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(out).To(ContainSubstring("Nothing is staged"))

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(upgraded).To(BeFalse())
			Expect(rebooted).To(BeFalse())
			Expect(read(filepath.Join(host, binPath))).To(Equal(newBinary))
		})

		// A release that only changes Kubernetes: the node is not rebooted in this phase.
		It("leaves Kubernetes to the Kubernetes phase on a node whose OS is on the target already", func() {
			host := newHost(fmt.Sprintf(ociDeployment, osImage))
			out, err := runStage(host, newBinary, false, "")
			Expect(err).ToNot(HaveOccurred(), out)

			out, upgraded, rebooted, err := runUpgrade(host, false)
			Expect(err).ToNot(HaveOccurred(), out)
			Expect(upgraded).To(BeFalse())
			Expect(rebooted).To(BeFalse())
			Expect(out).To(ContainSubstring("left to the Kubernetes upgrade phase"))
			Expect(read(filepath.Join(host, binPath))).To(Equal(oldBinary))
			Expect(filepath.Join(host, binPath+".elemental-previous")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, binPath+".elemental-staged")).ToNot(BeAnExistingFile())
			Expect(filepath.Join(host, "run", "elemental-onepass")).ToNot(BeAnExistingFile())
		})
	})
})
