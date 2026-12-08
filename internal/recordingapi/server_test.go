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

package recordingapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"
)

const (
	ns      = "tenant"
	runName = "run"
	uid     = "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"
)

var ref = recording.RunRef{Namespace: ns, Name: runName, UID: uid}

type staticSinks struct{ s recording.ReadWriteSink }

func (s staticSinks) Sink(context.Context) (recording.ReadWriteSink, error) { return s.s, nil }

type fakeLogs struct{ text string }

func (f fakeLogs) Stream(context.Context, string, string, *corev1.PodLogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(f.text)), nil
}

func setup(t *testing.T, objs ...client.Object) (*httptest.Server, *recordings3.Sink) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = konveyoriov1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	sink := recordings3.New(recordings3.NewMemoryStore(), "")
	srv := &Server{Sinks: staticSinks{sink}, Client: c, PodLogs: fakeLogs{text: "live 1\nlive 2\nlive 3\n"}, PollInterval: 5 * time.Millisecond, Log: logr.Discard()}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, sink
}

func seed(t *testing.T, sink *recordings3.Sink, state recording.State) {
	t.Helper()
	ctx := context.Background()
	if err := sink.WriteMeta(ctx, ref, recording.Meta{State: state, TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	tw, _ := sink.Open(ctx, ref, recording.StreamTranscript)
	_, _ = tw.Append(ctx, 0, []byte("{\"n\":0}\n{\"n\":1}\n{\"n\":2}\n"))
	lw, _ := sink.Open(ctx, ref, recording.StreamAgentLog)
	_, _ = lw.Append(ctx, 0, []byte("saved 1\nsaved 2\nsaved 3\n"))
}

func get(t *testing.T, ts *httptest.Server, path string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

func base() string { return "/agentruns/" + ns + "/run/" + uid }

// After the CR is gone, the recording is served from the sink alone.
func TestSavedTranscriptAndLogsAfterTheRunIsGone(t *testing.T) {
	ts, sink := setup(t)
	seed(t, sink, recording.StateComplete)

	resp, body := get(t, ts, base()+"/transcript?offset=1")
	if resp.StatusCode != 200 || body != "{\"n\":1}\n{\"n\":2}\n" {
		t.Fatalf("transcript = %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get(HeaderTranscriptStatus) != "complete" {
		t.Fatalf("status header = %q", resp.Header.Get(HeaderTranscriptStatus))
	}

	resp, body = get(t, ts, base()+"/logs?offset=8")
	if body != "saved 2\nsaved 3\n" || resp.Header.Get(HeaderLogSource) != SourceSaved || resp.Header.Get(HeaderLogLines) != "3" {
		t.Fatalf("logs = %q headers=%v", body, resp.Header)
	}

	// A client crossing from the live source resumes by line count.
	_, body = get(t, ts, base()+"/logs?line=2")
	if body != "saved 3\n" {
		t.Fatalf("logs by line = %q", body)
	}

	resp, body = get(t, ts, base()+"/recording")
	var rec struct {
		Meta *recording.Meta `json:"meta"`
	}
	if resp.StatusCode != 200 || json.Unmarshal([]byte(body), &rec) != nil || rec.Meta == nil || rec.Meta.State != recording.StateComplete {
		t.Fatalf("recording = %d %s", resp.StatusCode, body)
	}

	if resp, _ := get(t, ts, "/agentruns/"+ns+"/other/"+uid+"/transcript"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown recording = %d", resp.StatusCode)
	}
	if resp, _ := get(t, ts, base()+"/logs?container=sidecar"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown container = %d", resp.StatusCode)
	}
}

// While the pod exists, logs come from the live container log.
func TestLiveLogsWhileThePodExists(t *testing.T) {
	run := &konveyoriov1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: runName, Namespace: ns, UID: types.UID(uid)},
		Status: konveyoriov1alpha1.AgentRunStatus{
			Phase: konveyoriov1alpha1.AgentRunPhaseRunning, SandboxName: runName,
			Recording: &konveyoriov1alpha1.RecordingStatus{State: konveyoriov1alpha1.RecordingStateRecording},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: runName, Namespace: ns},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "agent", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}},
	}
	ts, sink := setup(t, run, pod)
	seed(t, sink, recording.StateRecording)

	resp, body := get(t, ts, base()+"/logs?line=1")
	if resp.Header.Get(HeaderLogSource) != SourceLive || body != "live 2\nlive 3\n" || resp.Header.Get(HeaderLogLines) != "3" {
		t.Fatalf("live logs = %q headers=%v", body, resp.Header)
	}
	if resp.Header.Get(HeaderTranscriptStatus) != "recording" {
		t.Fatalf("status from the CR = %q", resp.Header.Get(HeaderTranscriptStatus))
	}
}

// A skipped run says so, with its reason, and serves nothing.
func TestSkippedRun(t *testing.T) {
	run := &konveyoriov1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: runName, Namespace: ns, UID: types.UID(uid)},
		Status: konveyoriov1alpha1.AgentRunStatus{Recording: &konveyoriov1alpha1.RecordingStatus{
			State: konveyoriov1alpha1.RecordingStateSkipped, SkipReason: konveyoriov1alpha1.RecordingSkipApproveMode,
		}},
	}
	ts, _ := setup(t, run)
	resp, body := get(t, ts, base()+"/transcript")
	if resp.StatusCode != 200 || body != "" || resp.Header.Get(HeaderTranscriptSkipReason) != "approveMode" {
		t.Fatalf("skipped = %d %q %v", resp.StatusCode, body, resp.Header)
	}
}

// A follow keeps serving what the harness appends and ends when the
// recording is done.
func TestTranscriptFollow(t *testing.T) {
	run := &konveyoriov1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: runName, Namespace: ns, UID: types.UID(uid)},
		Status: konveyoriov1alpha1.AgentRunStatus{
			Phase:     konveyoriov1alpha1.AgentRunPhaseRunning,
			Recording: &konveyoriov1alpha1.RecordingStatus{State: konveyoriov1alpha1.RecordingStateRecording},
		},
	}
	ts, sink := setup(t, run)
	seed(t, sink, recording.StateRecording)
	ctx := context.Background()

	done := make(chan string)
	go func() {
		// The run is active: the follow ends once meta.json is terminal.
		_, body := get(t, ts, base()+"/transcript?offset=2&follow=true")
		done <- body
	}()
	time.Sleep(30 * time.Millisecond)
	tw, _ := sink.Open(ctx, ref, recording.StreamTranscript)
	_, _ = tw.Append(ctx, 3, []byte("{\"n\":3}\n"))
	_ = sink.Finalize(ctx, ref, recording.Meta{State: recording.StateComplete, TTLSeconds: 60})

	select {
	case body := <-done:
		if body != "{\"n\":2}\n{\"n\":3}\n" {
			t.Fatalf("followed transcript = %q", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow never ended")
	}
}
