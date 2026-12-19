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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Script that stops Kubernetes and reboots the node", func() {
	const (
		stopServer = "systemctl stop rke2-server.service"
		stopAgent  = "systemctl stop rke2-agent.service"
		killall    = "killall"
		reboot     = "systemctl reboot"
		// What the fake API servers below record.
		apiserverStoppedListening = "kube-apiserver stopped listening"
		apiserverExited           = "kube-apiserver exited"
		etcdStopped               = "etcd stopped"
		apiserverStopped          = "kube-apiserver stopped"
	)
	var tools, proc, log string
	var startProcessWith func(name, onTerm string, args ...string) int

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
		return startProcessWith(name, onTerm)
	}

	// startProcessWith is startProcess with the given shell commands run on every SIGTERM, and the given command line.
	startProcessWith = func(name, onTerm string, args ...string) int {
		cmd := exec.Command("/bin/sh", "-c", "trap '"+onTerm+"' TERM; while :; do sleep 0.1; done")
		cmd.Env = []string{"LOG=" + log, "NET=" + filepath.Join(proc, "net"), "PATH=" + os.Getenv("PATH")}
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
		cmdline := name + "\x00"
		for _, arg := range args {
			cmdline += arg + "\x00"
		}
		Expect(os.WriteFile(filepath.Join(proc, pid, "cmdline"), []byte(cmdline), 0o444)).To(Succeed())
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
			"APISERVER_DRAIN_WAIT=1",
			"APISERVER_EXIT_WAIT=1",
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
		Expect(steps[4:]).To(Equal([]string{apiserverStopped, etcdStopped, killall, reboot}))
		Expect(out).To(ContainSubstring("kube-apiserver stopped after"))
		Expect(out).To(ContainSubstring("Ending the remaining containers with " + filepath.Join(tools, "rke2-killall.sh")))
	})

	It("does not wait longer than it is told for a process that does not end, and reboots", func() {
		startProcess("kube-apiserver", true)
		startProcess("etcd", false)

		out, steps := run()
		Expect(out).To(ContainSubstring("kube-apiserver did not stop within 2s"))
		Expect(out).To(ContainSubstring("a second SIGTERM ends it"))
		Expect(out).To(ContainSubstring("kube-apiserver did not stop within 3s (still running: "))
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent,
			"kube-apiserver ignored the request", "kube-apiserver ignored the request", etcdStopped, killall, reboot,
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
			apiserverStopped, reboot, "reboot",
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
	// What /proc/net/tcp and tcp6 show: a header, then one socket per line. 0A is LISTEN, 01 ESTABLISHED; 192B is 6443.
	const tcpHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	listenLine := func(port string) string {
		return "   0: 00000000:" + port + " 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4711 1 0 100 0 0 10 0\n"
	}
	const establishedOn6443 = "   1: 0100007F:192B 0100007F:D431 01 00000000:00000000 00:00000000 00000000     0        0 4712 1 0 20 4 30 10 -1\n"
	writeNet := func(table, content string) {
		Expect(os.MkdirAll(filepath.Join(proc, "net"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(proc, "net", table), []byte(content), 0o644)).To(Succeed())
	}
	// An API server as kube-apiserver behaves with RKE2's flags: on the first SIGTERM it stops listening (its shutdown
	// hooks have run) and goes on running, held by its open watches; on the second it exits at once.
	apiserverHeldByWatches := func(table, content string) string {
		return "n=$((n+1)); if [ $n -eq 1 ]; then printf \"" + content + "\" > \"$NET/" + table + "\"; " +
			"echo kube-apiserver stopped listening >> \"$LOG\"; else echo kube-apiserver exited >> \"$LOG\"; exit 0; fi"
	}

	It("sends the API server a second SIGTERM soon after it stops listening, instead of waiting for it to end by itself", func() {
		writeNet("tcp", tcpHeader+listenLine("192B")+establishedOn6443)
		startProcessWith("kube-apiserver", apiserverHeldByWatches("tcp", tcpHeader+establishedOn6443), "--secure-port=6443")
		startProcess("etcd", false)

		started := time.Now()
		out, steps := run("APISERVER_STOP_WAIT=30", "APISERVER_DRAIN_WAIT=1")
		Expect(time.Since(started)).To(BeNumerically("<", 15*time.Second), out)
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent,
			apiserverStoppedListening, apiserverExited, etcdStopped, killall, reboot,
		}), out)
		Expect(out).To(MatchRegexp(`kube-apiserver stopped listening on port 6443 after [0-9]+s; its shutdown hooks have run`))
		Expect(out).To(ContainSubstring("a second SIGTERM ends it without waiting for its open watches"))
		Expect(out).To(MatchRegexp(`kube-apiserver stopped after [0-9]+s`))
		Expect(out).ToNot(ContainSubstring("did not stop"))
	})

	It("sends no second SIGTERM to an API server that ends by itself once it has stopped listening", func() {
		writeNet("tcp", tcpHeader+listenLine("192B"))
		onTerm := "printf \"" + tcpHeader + "\" > \"$NET/tcp\"; sleep 0.5; echo kube-apiserver stopped >> \"$LOG\"; exit 0"
		startProcessWith("kube-apiserver", onTerm)

		out, steps := run("APISERVER_DRAIN_WAIT=5")
		Expect(steps).To(Equal([]string{stopServer, stopAgent, apiserverStopped, killall, reboot}), out)
		Expect(out).ToNot(ContainSubstring("second SIGTERM"))
	})

	It("watches the port of the API server's --secure-port, also on IPv6, and not another listener", func() {
		// Something else listens on 6443 all the time; the API server listens on 7443 (1D13) over IPv6.
		writeNet("tcp", tcpHeader+listenLine("192B"))
		writeNet("tcp6", tcpHeader+listenLine("1D13"))
		startProcessWith("kube-apiserver", apiserverHeldByWatches("tcp6", tcpHeader), "--bind-address=::", "--secure-port=7443")

		started := time.Now()
		out, steps := run("APISERVER_STOP_WAIT=30")
		Expect(time.Since(started)).To(BeNumerically("<", 15*time.Second), out)
		Expect(out).To(ContainSubstring("kube-apiserver stopped listening on port 7443 after"))
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent, apiserverStoppedListening, apiserverExited, killall, reboot,
		}), out)
	})

	It("waits no longer than it is told for an API server that keeps listening, then sends the second SIGTERM", func() {
		writeNet("tcp", tcpHeader+listenLine("192B"))
		onTerm := "n=$((n+1)); if [ $n -eq 1 ]; then echo kube-apiserver kept listening >> \"$LOG\"; " +
			"else echo kube-apiserver exited >> \"$LOG\"; exit 0; fi"
		startProcessWith("kube-apiserver", onTerm)

		out, steps := run()
		Expect(out).To(ContainSubstring("kube-apiserver still listens on port 6443 after 2s"))
		Expect(steps).To(Equal([]string{
			stopServer, stopAgent, "kube-apiserver kept listening", apiserverExited, killall, reboot,
		}), out)
	})
})
