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
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	// jobFailureTimeout bounds the time spent on reading why a Job has failed.
	jobFailureTimeout = 10 * time.Second
	// jobFailureMaxLength is the longest failure text that is reported.
	jobFailureMaxLength = 600
)

// JobFailures reads why the attempts of a Helm job have failed, from the log of its newest failed pod.
type JobFailures struct {
	clientset kubernetes.Interface
}

// NewJobFailures creates a reader of Helm job failures using the in-cluster config.
func NewJobFailures() (*JobFailures, error) {
	cfg, err := config.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("retrieving cluster config: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating kubernetes client: %w", err)
	}

	return NewJobFailuresFor(clientset), nil
}

// NewJobFailuresFor creates a reader of Helm job failures on the given client.
func NewJobFailuresFor(clientset kubernetes.Interface) *JobFailures {
	return &JobFailures{clientset: clientset}
}

// Read returns the error that Helm reported in the newest failed pod of the given Job. It returns an empty
// text when there is no such pod or when it can not be read: the reason of a failure is a help, and reading
// it must never fail the reconciliation.
func (j *JobFailures) Read(ctx context.Context, job *batchv1.Job) string {
	if j == nil || j.clientset == nil || job == nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, jobFailureTimeout)
	defer cancel()

	pods, err := j.clientset.CoreV1().Pods(job.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: batchv1.JobNameLabel + "=" + job.Name,
	})
	if err != nil {
		return ""
	}

	newest := newestFailedPod(pods.Items)
	if newest == nil {
		return ""
	}

	raw, err := j.clientset.CoreV1().Pods(newest.Namespace).GetLogs(newest.Name, &corev1.PodLogOptions{
		TailLines:  ptr.To(int64(60)),
		LimitBytes: ptr.To(int64(32 * 1024)),
	}).DoRaw(ctx)
	if err != nil {
		return ""
	}

	return FailureFromLog(string(raw))
}

// newestFailedPod returns the failed pod that was created last, or nil when no pod has failed.
func newestFailedPod(pods []corev1.Pod) *corev1.Pod {
	var newest *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != corev1.PodFailed {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&pod.CreationTimestamp) {
			newest = pod
		}
	}
	return newest
}

// FailureFromLog returns the error that Helm printed last in the given log of a Helm job: the last line that
// starts with "Error:" and the lines that follow it. The lines that the shell of the job image traces
// (they start with "+") are left out. Returns an empty text when the log has no such line.
func FailureFromLog(log string) string {
	lines := strings.Split(log, "\n")

	start := -1
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "Error:") {
			start = i
		}
	}
	if start == -1 {
		return ""
	}

	var parts []string
	for _, line := range lines[start:] {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "+") {
			continue
		}
		parts = append(parts, line)
	}

	failure := strings.Join(parts, " ")
	if len(failure) > jobFailureMaxLength {
		failure = failure[:jobFailureMaxLength] + "…"
	}
	return failure
}
