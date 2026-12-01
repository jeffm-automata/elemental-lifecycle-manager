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

		pod := func(name, jobName string, phase corev1.PodPhase, age time.Duration) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              name,
					Namespace:         namespace,
					Labels:            map[string]string{batchv1.JobNameLabel: jobName},
					CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
				},
				Status: corev1.PodStatus{Phase: phase},
			}
		}

		It("returns nothing when the Job has no failed pod", func() {
			clientset := fake.NewClientset(
				pod("running", job.Name, corev1.PodRunning, time.Minute),
				pod("failed-of-another-job", "helm-install-other", corev1.PodFailed, time.Minute),
			)

			Expect(NewJobFailuresFor(clientset).Read(context.Background(), job)).To(BeEmpty())
			for _, action := range clientset.Actions() {
				Expect(action.GetSubresource()).NotTo(Equal("log"))
			}
		})

		It("reads the log of the newest failed pod of the Job", func() {
			clientset := fake.NewClientset(
				pod("older", job.Name, corev1.PodFailed, 5*time.Minute),
				pod("newest", job.Name, corev1.PodFailed, time.Minute),
				pod("running", job.Name, corev1.PodRunning, time.Second),
			)

			// The fake client answers every log request with the text "fake logs", which has no error of Helm.
			Expect(NewJobFailuresFor(clientset).Read(context.Background(), job)).To(BeEmpty())

			logRequests := 0
			for _, action := range clientset.Actions() {
				if action.GetSubresource() == "log" {
					logRequests++
				}
			}
			Expect(logRequests).To(Equal(1))

			pods, err := clientset.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(newestFailedPod(pods.Items).Name).To(Equal("newest"))
		})

		It("returns nothing without a client or a Job", func() {
			var none *JobFailures

			Expect(none.Read(context.Background(), job)).To(BeEmpty())
			Expect(NewJobFailuresFor(fake.NewClientset()).Read(context.Background(), nil)).To(BeEmpty())
		})
	})
})
