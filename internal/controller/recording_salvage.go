/*
Copyright 2026.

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

package controller

import (
	"bufio"
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
)

// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get

// salvageTimeout bounds one salvage pass: a pod-log read and a handful of
// sink calls.
const salvageTimeout = 60 * time.Second

// maxSalvageBytes bounds the tail one salvage pass will append.
const maxSalvageBytes = 64 * 1024 * 1024

// PodLogs streams a container's log through the Kubernetes API. The
// controller reads pod logs for two things only: the salvage pass, and
// the read listener's live source.
type PodLogs interface {
	Stream(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error)
}

// ClientsetPodLogs is PodLogs over a client-go clientset.
type ClientsetPodLogs struct{ Clientset kubernetes.Interface }

// Stream implements PodLogs.
func (c ClientsetPodLogs) Stream(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error) {
	return c.Clientset.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
}

// needsSalvage reports whether a terminal run's recording was started and
// never finalized by its harness — the backstop's case (ADR 0024 §2) —
// and the backstop has not yet settled it.
func needsSalvage(run *konveyoriov1alpha1.AgentRun) bool {
	rec := run.Status.Recording
	if rec == nil || rec.State != konveyoriov1alpha1.RecordingStateIncomplete || rec.Location == nil || rec.Settled {
		return false
	}
	for _, g := range rec.Gaps {
		if g.Reason == recording.GapHarnessLost && !g.Salvaged {
			return true
		}
	}
	return false
}

// reconcileRecordingBackstop settles, in the sink, a recording whose
// harness died without finalizing. When salvage is enabled it first makes
// one best-effort pass over the pod log, appending what the harness never
// flushed — anchored on the last durable flush time, not on line counts,
// which log rotation would break. Either way it writes the terminal
// meta.json the harness never wrote. meta.json is the marker that this ran:
// a terminal one is never touched again, so a failed status patch after a
// successful append cannot replay the tail.
//
// Salvaged content is unredacted by construction — the controller never
// holds the run's secret set (ADR 0024 §9) — and its gap says so.
func (r *AgentRunReconciler) reconcileRecordingBackstop(ctx context.Context, run *konveyoriov1alpha1.AgentRun) error {
	if !needsSalvage(run) || !r.Recording.Configured() {
		return nil
	}
	logger := log.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, salvageTimeout)
	defer cancel()

	sink, err := r.Recording.Sink(ctx)
	if err != nil {
		return fmt.Errorf("recording sink: %w", err)
	}
	ref := runRef(run)
	meta, err := sink.Meta(ctx, ref)
	switch {
	case stderrors.Is(err, recording.ErrNotFound):
		// The harness died before its first meta.json write. Make the
		// prefix self-describing before anything lands in it.
		meta = recording.Meta{State: recording.StateRecording, StartedAt: run.CreationTimestamp.Time}
		if run.Status.Recording.TTLSeconds != nil {
			meta.TTLSeconds = *run.Status.Recording.TTLSeconds
		}
		if err := sink.WriteMeta(ctx, ref, meta); err != nil {
			return fmt.Errorf("writing meta.json: %w", err)
		}
	case err != nil:
		return fmt.Errorf("reading meta.json: %w", err)
	}

	if meta.Terminal() {
		// Already settled — by an earlier pass whose status patch was lost,
		// or by a harness that finalized after all. Mirror it.
		markSalvaged(run, meta.Salvaged)
		return nil
	}

	end := time.Now()
	if run.Status.CompletionTime != nil {
		end = run.Status.CompletionTime.Time
	}
	from := meta.LastFlush
	if from.IsZero() {
		from = meta.StartedAt
	}
	salvaged := false
	if r.RecordingSalvage && r.PodLogs != nil && run.Status.SandboxName != "" {
		n, err := r.salvageLog(ctx, sink, ref, run, from)
		switch {
		case err != nil:
			logger.Info("recording salvage failed; the tail is lost", "agentRun", run.Name, "error", err.Error())
		case n > 0:
			salvaged = true
			logger.Info("salvaged unrecorded log tail", "agentRun", run.Name, "bytes", n)
		}
	}

	now := time.Now()
	meta.State = recording.StateIncomplete
	meta.Salvaged = salvaged
	meta.EndedAt = &now
	meta.LastFlush = now
	meta.Gaps = append(meta.Gaps, recording.Gap{From: from, To: end, Reason: recording.GapHarnessLost, Salvaged: salvaged})
	if meta.TTLSeconds == 0 && run.Status.Recording.TTLSeconds != nil {
		meta.TTLSeconds = *run.Status.Recording.TTLSeconds
	}
	if err := sink.Finalize(ctx, ref, meta); err != nil && !stderrors.Is(err, recording.ErrCompaction) {
		return fmt.Errorf("finalizing recording: %w", err)
	}
	markSalvaged(run, salvaged)
	return nil
}

// markSalvaged mirrors the backstop's outcome onto the status and marks
// the recording settled, so the backstop does not run again. meta.json
// stays the durable marker: if this status patch is lost, the next pass
// finds the terminal meta.json and only mirrors it.
func markSalvaged(run *konveyoriov1alpha1.AgentRun, salvaged bool) {
	rec := run.Status.Recording
	rec.Settled = true
	for i := range rec.Gaps {
		if rec.Gaps[i].Reason == recording.GapHarnessLost {
			rec.Gaps[i].Salvaged = salvaged
		}
	}
}

// salvageLog appends the agent container's log lines stamped after from.
func (r *AgentRunReconciler) salvageLog(ctx context.Context, sink recording.Sink, ref recording.RunRef, run *konveyoriov1alpha1.AgentRun, from time.Time) (int, error) {
	since := metav1.NewTime(from.Add(-time.Second)) // the API truncates to seconds
	limit := int64(maxSalvageBytes)
	rc, err := r.PodLogs.Stream(ctx, run.Namespace, run.Status.SandboxName, &corev1.PodLogOptions{
		Container:  agentContainerName,
		SinceTime:  &since,
		Timestamps: true,
		LimitBytes: &limit,
	})
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()

	var tail bytes.Buffer
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		ts, line, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil || !t.After(from) {
			continue // already recorded before the last durable flush
		}
		tail.WriteString(line)
		tail.WriteByte('\n')
	}
	if err := sc.Err(); err != nil && tail.Len() == 0 {
		return 0, err
	}
	if tail.Len() == 0 {
		return 0, nil
	}
	w, err := sink.Open(ctx, ref, recording.StreamAgentLog)
	if err != nil {
		return 0, err
	}
	defer func() { _ = w.Close() }()
	if _, err := w.Append(ctx, w.Length(), tail.Bytes()); err != nil {
		return 0, err
	}
	return tail.Len(), nil
}

// recordingBackstopRequeue is how soon a failed backstop pass is retried.
const recordingBackstopRequeue = time.Minute

// runBackstop runs the backstop for a terminal run and reports whether the
// status changed. Errors are logged and retried, never fatal: the run's
// own outcome is already settled.
func (r *AgentRunReconciler) runBackstop(ctx context.Context, run *konveyoriov1alpha1.AgentRun) (changed bool, requeue ctrl.Result) {
	if !needsSalvage(run) {
		return false, ctrl.Result{}
	}
	// A run can fail while its agent container has yet to start (a
	// startup deadline) or is still running: the sandbox outlives the
	// verdict. Finalizing then would race a live harness writing the same
	// recording, so the backstop waits until the container is done.
	if running, err := r.agentMayStillRun(ctx, run); err != nil || running {
		return false, ctrl.Result{RequeueAfter: recordingBackstopRequeue}
	}
	if err := r.reconcileRecordingBackstop(ctx, run); err != nil {
		log.FromContext(ctx).Info("recording backstop will be retried", "agentRun", run.Name, "error", err.Error())
		return false, ctrl.Result{RequeueAfter: recordingBackstopRequeue}
	}
	return true, ctrl.Result{}
}

// agentMayStillRun reports whether the run's agent container could still
// be writing its recording: the sandbox pod exists, is not finished, and
// its agent container has not terminated.
func (r *AgentRunReconciler) agentMayStillRun(ctx context.Context, run *konveyoriov1alpha1.AgentRun) (bool, error) {
	if run.Status.SandboxName == "" {
		return false, nil
	}
	var pod corev1.Pod
	err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.SandboxName}, &pod)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false, nil
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == agentContainerName {
			return cs.State.Terminated == nil, nil
		}
	}
	return true, nil // not started yet
}
