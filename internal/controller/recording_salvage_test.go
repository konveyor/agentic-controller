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
	"context"
	"io"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/konveyor/agentic-controller/recording"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"
)

type fakePodLogs struct {
	text  string
	calls int
	opts  *corev1.PodLogOptions
}

func (f *fakePodLogs) Stream(_ context.Context, _, _ string, opts *corev1.PodLogOptions) (io.ReadCloser, error) {
	f.calls++
	f.opts = opts
	return io.NopCloser(strings.NewReader(f.text)), nil
}

const lostRunName = "lost"

func lostHarnessRun() *konveyoriov1alpha1.AgentRun {
	end := metav1.NewTime(time.Date(2026, 11, 18, 14, 10, 0, 0, time.UTC))
	ttl := int64(3600)
	return &konveyoriov1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: lostRunName, Namespace: testNamespace, UID: types.UID(recTestUID)},
		Status: konveyoriov1alpha1.AgentRunStatus{
			Phase: konveyoriov1alpha1.AgentRunPhaseFailed, SandboxName: lostRunName, CompletionTime: &end,
			Recording: &konveyoriov1alpha1.RecordingStatus{
				State:      konveyoriov1alpha1.RecordingStateIncomplete,
				Location:   &konveyoriov1alpha1.RecordingLocation{Sink: "s3", Prefix: "x/"},
				TTLSeconds: &ttl,
				Gaps:       []konveyoriov1alpha1.RecordingGap{{Reason: recording.GapHarnessLost, To: end}},
			},
		},
	}
}

func TestSalvageAppendsOnlyTheUnrecordedTailOnce(t *testing.T) {
	ctx := context.Background()
	sink := recordings3.New(recordings3.NewMemoryStore(), "")
	run := lostHarnessRun()
	ref := runRef(run)
	lastFlush := time.Date(2026, 11, 18, 14, 5, 0, 500_000_000, time.UTC)
	if err := sink.WriteMeta(ctx, ref, recording.Meta{State: recording.StateRecording, LastFlush: lastFlush, TTLSeconds: 3600}); err != nil {
		t.Fatal(err)
	}
	w, _ := sink.Open(ctx, ref, recording.StreamAgentLog)
	_, _ = w.Append(ctx, 0, []byte("recorded line\n"))

	logs := &fakePodLogs{text: strings.Join([]string{
		"2026-11-18T14:05:00.100000000Z recorded line",
		"2026-11-18T14:05:01.000000000Z tail one",
		"2026-11-18T14:09:59.000000000Z tail two",
	}, "\n") + "\n"}
	r := &AgentRunReconciler{Client: podClient(t), Recording: NewStaticSinkProvider(recording.SinkS3, sink), RecordingSalvage: true, PodLogs: logs}

	if changed, res := r.runBackstop(ctx, run); !changed || res.RequeueAfter != 0 {
		t.Fatalf("runBackstop = %v, %+v", changed, res)
	}
	if logs.opts.SinceTime == nil || !logs.opts.Timestamps || logs.opts.Container != agentContainerName {
		t.Fatalf("pod log options = %+v", logs.opts)
	}
	rc, _ := sink.ReadStream(ctx, ref, recording.StreamAgentLog, 0)
	got, _ := io.ReadAll(rc)
	if string(got) != "recorded line\ntail one\ntail two\n" {
		t.Fatalf("agent.log = %q", got)
	}
	meta, _ := sink.Meta(ctx, ref)
	if meta.State != recording.StateIncomplete || !meta.Salvaged || len(meta.Gaps) != 1 || !meta.Gaps[0].Salvaged {
		t.Fatalf("meta = %+v", meta)
	}
	if !run.Status.Recording.Gaps[0].Salvaged {
		t.Fatalf("status gap not marked salvaged: %+v", run.Status.Recording.Gaps)
	}

	// A replayed reconcile (the status patch was lost) must not append the
	// tail again: the terminal meta.json is the marker.
	run.Status.Recording.Gaps[0].Salvaged = false
	run.Status.Recording.Settled = false
	if changed, _ := r.runBackstop(ctx, run); !changed {
		t.Fatal("second pass did not settle")
	}
	if logs.calls != 1 {
		t.Fatalf("pod log read %d times; want once", logs.calls)
	}
	rc, _ = sink.ReadStream(ctx, ref, recording.StreamAgentLog, 0)
	again, _ := io.ReadAll(rc)
	if string(again) != string(got) {
		t.Fatalf("tail replayed: %q", again)
	}
}

func TestBackstopWithoutSalvageStillSettlesTheSink(t *testing.T) {
	ctx := context.Background()
	sink := recordings3.New(recordings3.NewMemoryStore(), "")
	run := lostHarnessRun()
	r := &AgentRunReconciler{Client: podClient(t), Recording: NewStaticSinkProvider(recording.SinkS3, sink)} // salvage off
	if changed, _ := r.runBackstop(ctx, run); !changed {
		t.Fatal("backstop did not run")
	}
	// No meta.json existed: the backstop wrote one, terminal and incomplete,
	// so the reaper can expire the prefix.
	meta, err := sink.Meta(ctx, runRef(run))
	if err != nil || meta.State != recording.StateIncomplete || meta.Salvaged || meta.TTLSeconds != 3600 {
		t.Fatalf("meta = %+v, %v", meta, err)
	}
}

func TestSkippedRunIsNeverSalvaged(t *testing.T) {
	run := lostHarnessRun()
	run.Status.Recording = &konveyoriov1alpha1.RecordingStatus{State: konveyoriov1alpha1.RecordingStateSkipped, SkipReason: konveyoriov1alpha1.RecordingSkipDisabled}
	logs := &fakePodLogs{}
	r := &AgentRunReconciler{
		Client:           podClient(t),
		Recording:        NewStaticSinkProvider(recording.SinkS3, recordings3.New(recordings3.NewMemoryStore(), "")),
		RecordingSalvage: true, PodLogs: logs,
	}
	if changed, _ := r.runBackstop(context.Background(), run); changed || logs.calls != 0 {
		t.Fatalf("skipped run salvaged (changed=%v, calls=%d)", changed, logs.calls)
	}
}

// podClient is a fake client holding the given sandbox pods.
func podClient(t *testing.T, pods ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(recordingTestScheme(t)).WithObjects(pods...).Build()
}

func sandboxPod(agent corev1.ContainerState) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: lostRunName, Namespace: testNamespace},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
			{Name: agentContainerName, State: agent},
		}},
	}
}

// A run can fail while its agent container is yet to run or still
// running; the backstop waits rather than race the live harness, and
// settles once the container has terminated.
func TestBackstopWaitsForTheAgentContainer(t *testing.T) {
	ctx := context.Background()
	sink := recordings3.New(recordings3.NewMemoryStore(), "")
	for _, tc := range []struct {
		name  string
		state corev1.ContainerState
		wait  bool
	}{
		{"waiting", corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}}, true},
		{"running", corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, true},
		{"terminated", corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := lostHarnessRun()
			r := &AgentRunReconciler{Client: podClient(t, sandboxPod(tc.state)), Recording: NewStaticSinkProvider(recording.SinkS3, sink)}
			changed, res := r.runBackstop(ctx, run)
			if tc.wait && (changed || res.RequeueAfter == 0) {
				t.Fatalf("backstop ran over a live agent (changed=%v, %+v)", changed, res)
			}
			if !tc.wait && (!changed || !run.Status.Recording.Settled) {
				t.Fatalf("backstop did not settle (changed=%v, settled=%v)", changed, run.Status.Recording.Settled)
			}
		})
	}
}

// Once settled, the backstop never touches the sink again — even when no
// tail was salvaged.
func TestSettledRecordingIsLeftAlone(t *testing.T) {
	run := lostHarnessRun()
	run.Status.Recording.Settled = true
	r := &AgentRunReconciler{Client: podClient(t), Recording: NewStaticSinkProvider(recording.SinkS3, nil)}
	if changed, res := r.runBackstop(context.Background(), run); changed || res.RequeueAfter != 0 {
		t.Fatalf("settled recording revisited (changed=%v, %+v)", changed, res)
	}
}
