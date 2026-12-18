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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Script that stops Kubernetes and reboots the node", func() {
	const (
		stopServer = "systemctl stop rke2-server.service"
		stopAgent  = "systemctl stop rke2-agent.service"
		killall    = "killall"
		reboot     = "systemctl reboot"
	)
	var tools, proc, log string

	BeforeEach(func() {
		tools = GinkgoT().TempDir()
		proc = GinkgoT().TempDir()
		log = filepath.Join(GinkgoT().TempDir(), "log")

		// systemctl and the reboot command record what they are asked to do.
		systemctl := "#!/bin/sh\necho \"systemctl $*\" >> \"$LOG\"\n" +
			"if [ \"$1\" = reboot ] && [ -n \"$SYSTEMCTL_REBOOT_FAILS\" ]; then exit 1; fi\n"
		Expect(os.WriteFile(filepath.Join(tools, "systemctl"), []byte(systemctl), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tools, "reboot"), []byte("#!/bin/sh\necho reboot >> \"$LOG\"\n"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tools, "rke2-killall.sh"), []byte("#!/bin/sh\necho killall >> \"$LOG\"\n"), 0o755)).To(Succeed())
	})

	// startProcess starts a process that the script knows by the given name: the fake proc directory names it, the
	// process itself is real, so that the script can signal it and see it end. It records when it is asked to end, and
	// ends then unless it ignores the request.
	startProcess := func(name string, ignoresTerm bool) int {
		onTerm := "echo " + name + " stopped >> \"$LOG\"; exit 0"
		if ignoresTerm {
			onTerm = "echo " + name + " ignored the request >> \"$LOG\""
		}
		cmd := exec.Command("/bin/sh", "-c", "trap '"+onTerm+"' TERM; while :; do sleep 0.1; done")
		cmd.Env = []string{"LOG=" + log, "PATH=" + os.Getenv("PATH")}
		Expect(cmd.Start()).To(Succeed())
		// The process is waited for at once, so that it does not stay behind as a zombie that still answers signal 0.
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		DeferCleanup(func() {
			_ = cmd.Process.Kill()
			<-done
		})

		pid := strconv.Itoa(cmd.Process.Pid)
		Expect(os.MkdirAll(filepath.Join(proc, pid), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(proc, pid, "comm"), []byte(name+"\n"), 0o444)).To(Succeed())
		return cmd.Process.Pid
	}

	run := func(extraEnv ...string) (string, []string) {
		cmd := exec.Command(osUpgradeShell, "-c", stopAndRebootScript)
		cmd.Env = append([]string{
			"LOG=" + log,
			"PROC=" + proc,
			"KILLALL_CANDIDATES=" + filepath.Join(tools, "missing-killall.sh") + " " + filepath.Join(tools, "rke2-killall.sh"),
			"CONTROLLERS_STOP_WAIT=2",
			"APISERVER_STOP_WAIT=2",
			"ETCD_STOP_WAIT=2",
			"PATH=" + tools + string(os.PathListSeparator) + os.Getenv("PATH"),
		}, extraEnv...)
		out, err := cmd.CombinedOutput()
		Expect(err).ToNot(HaveOccurred(), string(out))

		content, err := os.ReadFile(log)
		Expect(err).ToNot(HaveOccurred())
		return string(out), strings.Split(strings.TrimSpace(string(content)), "\n")
	}

	It("stops rke2, then the controllers, the API server and etcd in this order, ends the rest and reboots", func() {
		startProcess("etcd", false)
		startProcess("kube-apiserver", false)
		startProcess("kube-scheduler", false)
		startProcess("kube-controller", false)

		out, steps := run()
		Expect(steps).To(HaveLen(8), out)
		Expect(steps[:2]).To(Equal([]string{stopServer, stopAgent}))
		Expect(steps[2:4]).To(ConsistOf("kube-scheduler stopped", "kube-controller stopped"))
		Expect(steps[4:]).To(Equal([]string{"kube-apiserver stopped", "etcd stopped", killall, reboot}))
		Expect(out).To(ContainSubstring("kube-apiserver stopped after"))
		Expect(out).To(ContainSubstring("Ending the remaining containers with " + filepath.Join(tools, "rke2-killall.sh")))
	})

	It("does not wait longer than it is told for a process that does not end, and reboots", func() {
		startProcess("kube-apiserver", true)
		startProcess("etcd", false)

		out, steps := run()
		Expect(out).To(ContainSubstring("kube-apiserver did not stop within 2s"))
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent,
			"kube-apiserver ignored the request", "etcd stopped", killall, reboot,
		}), out)
	})

	It("reboots a worker node, which has none of the control plane processes, after rke2 and its containers", func() {
		out, steps := run()
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent, killall, reboot,
		}), out)
	})

	It("reboots without rke2-killall.sh, and with the reboot command when systemctl cannot reboot", func() {
		startProcess("kube-apiserver", false)

		out, steps := run("KILLALL_CANDIDATES="+filepath.Join(tools, "missing-killall.sh"), "SYSTEMCTL_REBOOT_FAILS=1")
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent,
			"kube-apiserver stopped", reboot, "reboot",
		}), out)
	})

	It("reboots when rke2-killall.sh fails", func() {
		Expect(os.WriteFile(filepath.Join(tools, "rke2-killall.sh"), []byte("#!/bin/sh\necho killall >> \"$LOG\"\nexit 3\n"), 0o755)).To(Succeed())

		out, steps := run()
		Expect(out).To(ContainSubstring("ended with an error; the node is rebooted anyway"))
		Expect(steps[len(steps)-2:]).To(Equal([]string{killall, reboot}))
	})

	It("looks only at processes with exactly the name it stops", func() {
		startProcess("etcdctl", false)
		startProcess("kube-apiserver-x", false)

		out, steps := run()
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent, killall, reboot,
		}), out)
	})
})
