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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"
)

const (
	recTestControllerNS = "controller-ns"
	recTestSecret       = "recording-sink"
	recTestUID          = "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"
	recTestGateway      = "gateway"
)

func recordingTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, konveyoriov1alpha1.AddToScheme, sandboxv1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func recordingSinkSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: recTestSecret, Namespace: recTestControllerNS},
		Data: map[string][]byte{
			recording.SecretKeyEndpoint:              []byte("minio.storage:9000"),
			recording.SecretKeyBucket:                []byte("runs"),
			recording.SecretKeyPrefix:                []byte("konveyor"),
			recording.SecretKeyInsecure:              []byte("true"),
			recording.SecretKeyAccessKeyID:           []byte("admin"),
			recording.SecretKeySecretAccessKey:       []byte("admin-secret"),
			recording.SecretKeyWriterAccessKeyID:     []byte("writer"),
			recording.SecretKeyWriterSecretAccessKey: []byte("writer-secret"),
		},
	}
}

// reconcileRecordedRun drives a run through sandbox creation with a
// configured S3 sink and returns the client and the run.
func reconcileRecordedRun(t *testing.T, mutate func(*konveyoriov1alpha1.AgentRun)) (client.Client, *konveyoriov1alpha1.AgentRun) {
	t.Helper()
	ctx := context.Background()
	scheme := recordingTestScheme(t)
	agent := &konveyoriov1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: testNamespace},
		Spec:       konveyoriov1alpha1.AgentSpec{Image: "agent:latest", Gateways: []konveyoriov1alpha1.AgentGatewayRef{{Ref: recTestGateway}}},
		Status:     konveyoriov1alpha1.AgentStatus{Conditions: []metav1.Condition{{Type: ConditionTypeReady, Status: metav1.ConditionTrue}}},
	}
	gateway := &konveyoriov1alpha1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: recTestGateway, Namespace: testNamespace},
		Status:     konveyoriov1alpha1.GatewayStatus{Conditions: []metav1.Condition{{Type: ConditionTypeReady, Status: metav1.ConditionTrue}}},
	}
	run := &konveyoriov1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "rec-run", Namespace: testNamespace, UID: types.UID(recTestUID)},
		Spec: konveyoriov1alpha1.AgentRunSpec{
			AgentRef: agent.Name,
			Gateway:  recTestGateway,
			// A user copy of a managed variable must never reach the pod.
			Env: []corev1.EnvVar{
				{Name: recording.EnvRunName, Value: "someone-elses-run"},
				{Name: recording.EnvS3Prefix, Value: "elsewhere"},
			},
		},
	}
	if mutate != nil {
		mutate(run)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(run).
		WithObjects(agent, gateway, run, recordingSinkSecret()).Build()
	provider := NewSinkProvider(recording.SinkS3,
		types.NamespacedName{Namespace: recTestControllerNS, Name: recTestSecret}, c)
	r := &AgentRunReconciler{Client: c, Scheme: scheme, SkillLoaderImage: "loader:latest", Recording: provider}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(run), run); err != nil {
		t.Fatal(err)
	}
	return c, run
}

func envMap(env []corev1.EnvVar) map[string]corev1.EnvVar {
	m := map[string]corev1.EnvVar{}
	for _, e := range env {
		if _, dup := m[e.Name]; dup {
			m[e.Name+"#dup"] = e
		}
		m[e.Name] = e
	}
	return m
}

func TestRecordedRunProjectsSinkAndStatus(t *testing.T) {
	c, run := reconcileRecordedRun(t, nil)

	rec := run.Status.Recording
	if rec == nil || rec.State != konveyoriov1alpha1.RecordingStateRecording {
		t.Fatalf("status.recording = %+v; want recording", rec)
	}
	wantPrefix := "konveyor/agentruns/" + testNamespace + "/rec-run-" + recTestUID + "/"
	if rec.Location == nil || rec.Location.Sink != "s3" || rec.Location.Prefix != wantPrefix {
		t.Fatalf("location = %+v; want s3 %s", rec.Location, wantPrefix)
	}
	if rec.TTLSeconds == nil || *rec.TTLSeconds != int64(DefaultRecordingTTL/time.Second) {
		t.Fatalf("ttlSeconds = %v", rec.TTLSeconds)
	}

	var sandbox sandboxv1beta1.Sandbox
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(run), &sandbox); err != nil {
		t.Fatal(err)
	}
	pod := sandbox.Spec.PodTemplate
	if pod.ObjectMeta.Annotations[annotationAgentRunUID] != recTestUID {
		t.Fatalf("pod annotations = %v", pod.ObjectMeta.Annotations)
	}
	env := envMap(pod.Spec.Containers[0].Env)
	for name, e := range env {
		if len(name) > 4 && name[len(name)-4:] == "#dup" {
			t.Fatalf("variable %s emitted twice: %+v", name, e)
		}
	}
	if env[recording.EnvSink].Value != "s3" {
		t.Fatalf("%s = %+v", recording.EnvSink, env[recording.EnvSink])
	}
	if f := env[recording.EnvRunName].ValueFrom; f == nil || f.FieldRef == nil {
		t.Fatalf("run name not from the downward API: %+v", env[recording.EnvRunName])
	}
	if f := env[recording.EnvS3Prefix].ValueFrom; f == nil || f.SecretKeyRef == nil || f.SecretKeyRef.Name != "rec-run"+recordingSecretSuffix {
		t.Fatalf("prefix not from the per-run Secret: %+v", env[recording.EnvS3Prefix])
	}

	// The harness gets the narrower writer credential, in its own
	// namespace, owned by the run.
	var projected corev1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "rec-run" + recordingSecretSuffix}, &projected); err != nil {
		t.Fatal(err)
	}
	if string(projected.Data[recording.EnvS3AccessKeyID]) != "writer" {
		t.Fatalf("projected credential = %q; want the writer credential", projected.Data[recording.EnvS3AccessKeyID])
	}
	if len(projected.OwnerReferences) != 1 || projected.OwnerReferences[0].Name != run.Name {
		t.Fatalf("projected Secret not owned by the run: %+v", projected.OwnerReferences)
	}

	// The loader tees to the relay volume; the agent reads it.
	loader := pod.Spec.InitContainers[0]
	if envMap(loader.Env)[recording.EnvSkillLoaderLog].Value != skillLoaderLogPath {
		t.Fatalf("loader env = %+v", loader.Env)
	}
	found := false
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == recordingRelayVolumeName && m.ReadOnly {
			found = true
		}
	}
	if !found {
		t.Fatal("agent container does not mount the relay volume read-only")
	}
}

func TestRecordingGate(t *testing.T) {
	off := false
	cases := map[string]struct {
		mutate func(*konveyoriov1alpha1.AgentRun)
		want   konveyoriov1alpha1.RecordingSkipReason
	}{
		"opt-out": {func(r *konveyoriov1alpha1.AgentRun) {
			r.Spec.Recording = &konveyoriov1alpha1.RecordingSpec{Enabled: &off}
		}, konveyoriov1alpha1.RecordingSkipDisabled},
		"approve mode": {func(r *konveyoriov1alpha1.AgentRun) {
			r.Spec.Execution = &konveyoriov1alpha1.ExecutionSpec{Mode: konveyoriov1alpha1.ExecutionModeApprove}
		}, konveyoriov1alpha1.RecordingSkipApproveMode},
		"ask user": {func(r *konveyoriov1alpha1.AgentRun) {
			r.Spec.Execution = &konveyoriov1alpha1.ExecutionSpec{AskUser: true}
		}, konveyoriov1alpha1.RecordingSkipAskUser},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, run := reconcileRecordedRun(t, tc.mutate)
			rec := run.Status.Recording
			if rec == nil || rec.State != konveyoriov1alpha1.RecordingStateSkipped || rec.SkipReason != tc.want {
				t.Fatalf("status.recording = %+v; want skipped/%s", rec, tc.want)
			}
			var sandbox sandboxv1beta1.Sandbox
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(run), &sandbox); err != nil {
				t.Fatal(err)
			}
			env := envMap(sandbox.Spec.PodTemplate.Spec.Containers[0].Env)
			if e, ok := env[recording.EnvSink]; !ok || e.Value != "" {
				t.Fatalf("skipped run must carry an explicitly empty sink, got %+v", e)
			}
			if _, ok := env[recording.EnvRunName]; ok {
				t.Fatal("a user copy of a managed recording variable reached the pod")
			}
			var secrets corev1.SecretList
			_ = c.List(context.Background(), &secrets, client.InNamespace(testNamespace))
			for _, s := range secrets.Items {
				if s.Name == run.Name+recordingSecretSuffix {
					t.Fatal("skipped run received a sink credential")
				}
			}
		})
	}

	// No sink configured at all.
	run := &konveyoriov1alpha1.AgentRun{}
	if state, reason := recordingDecision(run, nil); state != konveyoriov1alpha1.RecordingStateSkipped || reason != konveyoriov1alpha1.RecordingSkipNoSink {
		t.Fatalf("no sink: %s/%s", state, reason)
	}
}

func terminalRecordingRun(td string) *konveyoriov1alpha1.AgentRun {
	start := metav1.NewTime(time.Date(2026, 11, 18, 14, 0, 0, 0, time.UTC))
	end := metav1.NewTime(start.Add(10 * time.Minute))
	ttl := int64(3600)
	run := &konveyoriov1alpha1.AgentRun{
		Status: konveyoriov1alpha1.AgentRunStatus{
			Phase:          konveyoriov1alpha1.AgentRunPhaseSucceeded,
			StartTime:      &start,
			CompletionTime: &end,
			Recording:      &konveyoriov1alpha1.RecordingStatus{State: konveyoriov1alpha1.RecordingStateRecording, TTLSeconds: &ttl},
		},
	}
	if td != "" {
		run.Status.TerminationData = &runtime.RawExtension{Raw: []byte(td)}
	}
	return run
}

func TestSettleRecording(t *testing.T) {
	r := &AgentRunReconciler{}

	run := terminalRecordingRun(`{"exitCode":0,"recording":{"state":"complete"}}`)
	r.settleRecording(run)
	if got := run.Status.Recording; got.State != konveyoriov1alpha1.RecordingStateComplete ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(&metav1.Time{Time: run.Status.CompletionTime.Add(time.Hour)}) {
		t.Fatalf("complete report: %+v", got)
	}

	run = terminalRecordingRun(`{"exitCode":1,"recording":{"state":"incomplete","gapCount":9,"gaps":[{"from":"2026-11-18T14:05:01Z","to":"2026-11-18T14:05:44Z","reason":"dropped"}]}}`)
	r.settleRecording(run)
	if got := run.Status.Recording; got.State != konveyoriov1alpha1.RecordingStateIncomplete || got.GapCount != 9 || len(got.Gaps) != 1 {
		t.Fatalf("incomplete report: %+v", got)
	}

	// The harness died without reporting: incomplete, with a gap from the
	// run's start to its end.
	run = terminalRecordingRun(`{"exitCode":137}`)
	r.settleRecording(run)
	got := run.Status.Recording
	if got.State != konveyoriov1alpha1.RecordingStateIncomplete || len(got.Gaps) != 1 || got.Gaps[0].Reason != recording.GapHarnessLost ||
		!got.Gaps[0].From.Equal(run.Status.StartTime) {
		t.Fatalf("missing report: %+v", got)
	}

	// The harness gated itself (ask_user switched on through its env).
	run = terminalRecordingRun(`{"recording":{"state":"skipped","skipReason":"askUser"}}`)
	r.settleRecording(run)
	if got := run.Status.Recording; got.State != konveyoriov1alpha1.RecordingStateSkipped || got.SkipReason != konveyoriov1alpha1.RecordingSkipAskUser || got.ExpiresAt != nil {
		t.Fatalf("harness skip: %+v", got)
	}

	// A skipped run stays skipped; it never becomes incomplete.
	run = terminalRecordingRun("")
	run.Status.Recording = &konveyoriov1alpha1.RecordingStatus{State: konveyoriov1alpha1.RecordingStateSkipped, SkipReason: konveyoriov1alpha1.RecordingSkipDisabled}
	r.settleRecording(run)
	if run.Status.Recording.State != konveyoriov1alpha1.RecordingStateSkipped {
		t.Fatalf("skipped run changed: %+v", run.Status.Recording)
	}
}

func TestStaticSinkProvider(t *testing.T) {
	sink := recordings3.New(recordings3.NewMemoryStore(), "")
	p := NewStaticSinkProvider(recording.SinkS3, sink)
	got, err := p.Sink(context.Background())
	if err != nil || got != sink {
		t.Fatalf("Sink() = %v, %v", got, err)
	}
	var none *SinkProvider
	if none.Configured() {
		t.Fatal("nil provider reports configured")
	}
}

// On the Hub sink a run is handed Hub's URL and, at most, the optional
// writer token: never the controller's own token.
func TestHubSinkProjection(t *testing.T) {
	ctx := context.Background()
	scheme := recordingTestScheme(t)
	sinkSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: recTestSecret, Namespace: recTestControllerNS},
		Data: map[string][]byte{
			recording.SecretKeyEndpoint:    []byte("http://tackle-hub:8080/"),
			recording.SecretKeyToken:       []byte("controller-token"),
			recording.SecretKeyWriterToken: []byte("writer-token"),
		},
	}
	run := &konveyoriov1alpha1.AgentRun{ObjectMeta: metav1.ObjectMeta{Name: "hub-run", Namespace: testNamespace, UID: types.UID(recTestUID)}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(run, sinkSecret).Build()
	provider := NewSinkProvider(recording.SinkHub, client.ObjectKeyFromObject(sinkSecret), c)
	r := &AgentRunReconciler{Client: c, Scheme: scheme, Recording: provider}

	plan, err := r.planRecording(ctx, run)
	if err != nil || !plan.recorded {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range plan.env {
		env[e.Name] = e
	}
	if env[recording.EnvSink].Value != string(recording.SinkHub) {
		t.Fatalf("sink env = %+v", env[recording.EnvSink])
	}
	if _, ok := env[recording.EnvS3AccessKeyID]; ok {
		t.Fatal("S3 variables projected for the hub sink")
	}
	var projected corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: "hub-run" + recordingSecretSuffix}, &projected); err != nil {
		t.Fatal(err)
	}
	if string(projected.Data[recording.EnvHubURL]) != "http://tackle-hub:8080" ||
		string(projected.Data[recording.EnvHubToken]) != "writer-token" {
		t.Fatalf("projected = %v", projected.Data)
	}
	for _, v := range projected.Data {
		if string(v) == "controller-token" {
			t.Fatal("the controller's own Hub token was handed to a run")
		}
	}
	if plan.status.Location == nil || plan.status.Location.Sink != "hub" || plan.status.Location.Prefix != runRef(run).Dir() {
		t.Fatalf("location = %+v", plan.status.Location)
	}
	if s, err := provider.Sink(ctx); err != nil || s == nil {
		t.Fatalf("controller sink = %v, %v", s, err)
	}
}
