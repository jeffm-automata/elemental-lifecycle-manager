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

package helm

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var _ = Describe("Reason of a failed Helm job", func() {
	Describe("FailureFromLog", func() {
		It("returns the last error that Helm printed, with the lines that explain it and without the traced commands", func() {
			log := strings.Join([]string{
				"+ helm upgrade cert-manager https://charts.example.com/cert-manager-v1.20.3.tgz --values /config/values-10_HelmChart_Values.yaml",
				"Error: UPGRADE FAILED: an earlier attempt",
				"+ exit 1",
				"+ helm upgrade cert-manager https://charts.example.com/cert-manager-v1.20.3.tgz --values /config/values-10_HelmChart_Values.yaml",
				"Error: UPGRADE FAILED: values don't meet the specifications of the schema(s) in the following chart(s):",
				"cert-manager:",
				"- at '/replicaCount': got string, want integer",
				"",
				"+ exit 1",
				"",
			}, "\n")

			Expect(FailureFromLog(log)).To(Equal("Error: UPGRADE FAILED: values don't meet the specifications of the schema(s) " +
				"in the following chart(s): cert-manager: - at '/replicaCount': got string, want integer"))
		})

		It("returns nothing for a log without an error of Helm", func() {
			Expect(FailureFromLog("+ helm upgrade chart\nRelease \"chart\" has been upgraded. Happy Helming!\n")).To(BeEmpty())
			Expect(FailureFromLog("")).To(BeEmpty())
		})

		It("shortens a long error", func() {
			failure := FailureFromLog("Error: " + strings.Repeat("x", 5000))

			Expect(len(failure)).To(BeNumerically("<=", jobFailureMaxLength+len("…")))
			Expect(failure).To(HaveSuffix("…"))
		})
	})

	Describe("JobFailures", func() {
		const namespace = "kube-system"

		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "helm-install-chart", Namespace: namespace}}

		pod := func(name, jobName string, phase corev1.PodPhase, age time.Duration, statuses ...corev1.ContainerStatus) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              name,
					Namespace:         namespace,
					Labels:            map[string]string{batchv1.JobNameLabel: jobName},
					CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
				},
				Status: corev1.PodStatus{Phase: phase, ContainerStatuses: statuses},
			}
		}

		// restarted is the status of a container that was restarted the given number of times after it ended with the exit code.
		restarted := func(times int32, exitCode int32) corev1.ContainerStatus {
			return corev1.ContainerStatus{
				Name:                 "helm",
				RestartCount:         times,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode}},
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}
		}

		logRequests := func(clientset *fake.Clientset) []*corev1.PodLogOptions {
			var requests []*corev1.PodLogOptions
			for _, action := range clientset.Actions() {
				if action.GetSubresource() == "log" {
					requests = append(requests, action.(k8stesting.GenericAction).GetValue().(*corev1.PodLogOptions))
				}
			}
			return requests
		}

		It("counts nothing and reads no log when no attempt of the Job has failed", func() {
			clientset := fake.NewClientset(
				pod("running", job.Name, corev1.PodRunning, time.Minute),
				pod("restarted-after-success", job.Name, corev1.PodRunning, time.Minute, restarted(2, 0)),
				pod("failed-of-another-job", "helm-install-other", corev1.PodFailed, time.Minute),
			)

			attempts, reason := NewJobFailuresFor(clientset).Read(context.Background(), job)

			Expect(attempts).To(BeZero())
			Expect(reason).To(BeEmpty())
			Expect(logRequests(clientset)).To(BeEmpty())
		})

		It("counts the restarts of the container of a running pod, as the pods of the Helm Controller fail, and reads the log of the container before the restart", func() {
			clientset := fake.NewClientset(pod("crash-loop", job.Name, corev1.PodRunning, time.Minute, restarted(4, 1)))

			attempts, _ := NewJobFailuresFor(clientset).Read(context.Background(), job)

			Expect(attempts).To(Equal(int32(4)))
			// The fake client answers "fake logs", which has no error of Helm: the log of the container that runs is read as well.
			requests := logRequests(clientset)
			Expect(requests).To(HaveLen(2))
			Expect(requests[0].Previous).To(BeTrue())
			Expect(requests[1].Previous).To(BeFalse())
			Expect(requests[0].LimitBytes).To(BeNil())
			Expect(*requests[0].TailLines).To(BeNumerically(">", 0))
		})

		It("counts failed pods, and reads the log of the newest of them", func() {
			clientset := fake.NewClientset(
				pod("older", job.Name, corev1.PodFailed, 5*time.Minute),
				pod("newest", job.Name, corev1.PodFailed, time.Minute),
				pod("running", job.Name, corev1.PodRunning, time.Second),
			)

			attempts, _ := NewJobFailuresFor(clientset).Read(context.Background(), job)

			Expect(attempts).To(Equal(int32(2)))
			requests := logRequests(clientset)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Previous).To(BeFalse())

			pods, err := clientset.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(newestFailedPod(pods.Items).Name).To(Equal("newest"))
		})

		It("counts a container that has just ended with an error together with its restarts", func() {
			status := restarted(2, 1)
			status.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}

			Expect(failedAttempts(pod("p", job.Name, corev1.PodRunning, time.Minute, status))).To(Equal(int32(3)))
		})

		It("returns nothing without a client or a Job", func() {
			var none *JobFailures

			attempts, reason := none.Read(context.Background(), job)
			Expect(attempts).To(BeZero())
			Expect(reason).To(BeEmpty())

			attempts, reason = NewJobFailuresFor(fake.NewClientset()).Read(context.Background(), nil)
			Expect(attempts).To(BeZero())
			Expect(reason).To(BeEmpty())
		})
	})
})
