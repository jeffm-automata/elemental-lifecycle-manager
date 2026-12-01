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
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// jobFailureTimeout bounds the time spent on reading why a Job has failed.
	jobFailureTimeout = 10 * time.Second
	// jobFailureMaxLength is the longest failure text that is reported.
	jobFailureMaxLength = 600
	// jobFailureLogLines and jobFailureLogBytes bound what is read and kept of a pod's log: its end.
	jobFailureLogLines = 80
	jobFailureLogBytes = 256 * 1024
)

// JobFailures reads how often and why the attempts of a Helm job have failed, from the pods of the job.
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

// Read returns how many attempts of the given Job have failed and the error that Helm reported in the newest of
// them. An attempt is a pod of the Job that failed, or a restart of a container in a pod of the Job after a
// non-zero exit: the pods of the Helm Controller's jobs restart their container in place (restart policy
// OnFailure), so the Job itself counts no failure while Helm fails again and again. It returns zero and an
// empty text when the pods can not be read: the reason of a failure is a help, and reading it must never fail
// the reconciliation.
func (j *JobFailures) Read(ctx context.Context, job *batchv1.Job) (int32, string) {
	if j == nil || j.clientset == nil || job == nil {
		return 0, ""
	}

	ctx, cancel := context.WithTimeout(ctx, jobFailureTimeout)
	defer cancel()

	pods, err := j.clientset.CoreV1().Pods(job.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: batchv1.JobNameLabel + "=" + job.Name,
	})
	if err != nil {
		return 0, ""
	}

	var attempts int32
	for i := range pods.Items {
		attempts += failedAttempts(&pods.Items[i])
	}

	newest := newestFailedPod(pods.Items)
	if newest == nil {
		return attempts, ""
	}

	// The log of the attempt that failed last: that of the container before the restart, when there was one,
	// else (or when that log is gone) the log of the container as it is.
	previous := newest.Status.Phase != corev1.PodFailed && restartedAfterFailure(newest)
	raw, err := j.podLog(ctx, newest, previous)
	if err != nil && previous {
		raw, err = j.podLog(ctx, newest, false)
	}
	if err != nil {
		logf.FromContext(ctx).Info("The log of a failed attempt of a Helm job could not be read",
			"pod", newest.Name, "error", err.Error())
		return attempts, ""
	}

	reason := FailureFromLog(raw)
	if reason == "" && previous {
		// The container before the restart left nothing that reads as an error of Helm: the one that runs may have.
		if current, err := j.podLog(ctx, newest, false); err == nil {
			reason = FailureFromLog(current)
		}
	}
	return attempts, reason
}

// podLog returns the end of the log of the given pod. Only the number of lines is limited in the request:
// a limit in bytes cuts a long tail at its end, where the error is.
func (j *JobFailures) podLog(ctx context.Context, pod *corev1.Pod, previous bool) (string, error) {
	raw, err := j.clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		TailLines: ptr.To(int64(jobFailureLogLines)),
		Previous:  previous,
	}).DoRaw(ctx)
	if err != nil {
		return "", err
	}

	if len(raw) > jobFailureLogBytes {
		raw = raw[len(raw)-jobFailureLogBytes:]
	}
	return string(raw), nil
}

// failedAttempts returns the number of failed attempts that the given pod of a Job stands for.
func failedAttempts(pod *corev1.Pod) int32 {
	var attempts int32
	for _, status := range pod.Status.ContainerStatuses {
		if last := status.LastTerminationState.Terminated; last != nil && last.ExitCode != 0 {
			attempts += status.RestartCount
		}
		if now := status.State.Terminated; now != nil && now.ExitCode != 0 {
			attempts++
		}
	}

	if attempts == 0 && pod.Status.Phase == corev1.PodFailed {
		attempts = 1
	}
	return attempts
}

// restartedAfterFailure reports whether a container of the pod was restarted after it ended with an error.
func restartedAfterFailure(pod *corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if last := status.LastTerminationState.Terminated; last != nil && last.ExitCode != 0 && status.RestartCount > 0 {
			return true
		}
	}
	return false
}

// newestFailedPod returns the pod with a failed attempt that was created last, or nil when no pod has one.
func newestFailedPod(pods []corev1.Pod) *corev1.Pod {
	var newest *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if failedAttempts(pod) == 0 {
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
