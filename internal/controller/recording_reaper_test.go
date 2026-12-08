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
	stderrors "errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"
)

func TestReaperDeletesOnlyExpiredInactiveRecordings(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)
	recent := now.Add(-10 * time.Minute)
	sink := recordings3.New(recordings3.NewMemoryStore(), "pfx")

	mk := func(name, uid string, state recording.State, lastFlush time.Time) recording.RunRef {
		ref := recording.RunRef{Namespace: testNamespace, Name: name, UID: uid}
		if err := sink.WriteMeta(ctx, ref, recording.Meta{State: state, LastFlush: lastFlush, TTLSeconds: 3600}); err != nil {
			t.Fatal(err)
		}
		w, _ := sink.Open(ctx, ref, recording.StreamAgentLog)
		_, _ = w.Append(ctx, 0, []byte("x\n"))
		return ref
	}
	uid := func(n byte) string {
		return "00000000-0000-0000-0000-0000000000" + string([]byte{'0' + n/10, '0' + n%10})
	}

	expiredDone := mk("expired-done", uid(1), recording.StateComplete, old)
	freshDone := mk("fresh-done", uid(2), recording.StateComplete, recent)
	// Quiet but active: stale flushes, run still Running. Never touched.
	quietActive := mk("quiet-active", uid(3), recording.StateRecording, old)
	// Abandoned: non-terminal meta, run finished.
	abandoned := mk("abandoned", uid(4), recording.StateRecording, old)
	// Abandoned: non-terminal meta, CR gone.
	orphan := mk("orphan", uid(5), recording.StateRecording, old)
	// Same name as a live run, different UID: the old recording's run is gone.
	recycled := mk("quiet-active", uid(6), recording.StateComplete, old)

	runs := []client.Object{
		&konveyoriov1alpha1.AgentRun{ObjectMeta: metav1.ObjectMeta{Name: "quiet-active", Namespace: testNamespace, UID: types.UID(uid(3))},
			Status: konveyoriov1alpha1.AgentRunStatus{Phase: konveyoriov1alpha1.AgentRunPhaseRunning}},
		&konveyoriov1alpha1.AgentRun{ObjectMeta: metav1.ObjectMeta{Name: "abandoned", Namespace: testNamespace, UID: types.UID(uid(4))},
			Status: konveyoriov1alpha1.AgentRunStatus{Phase: konveyoriov1alpha1.AgentRunPhaseFailed}},
	}
	c := fake.NewClientBuilder().WithScheme(recordingTestScheme(t)).WithObjects(runs...).WithStatusSubresource(runs...).Build()
	reaper := &RecordingReaper{Sinks: NewStaticSinkProvider(recording.SinkS3, sink), Reader: c, Now: func() time.Time { return now }, Log: logr.Discard()}

	n, err := reaper.Reap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("deleted %d; want 4", n)
	}
	for _, ref := range []recording.RunRef{expiredDone, abandoned, orphan, recycled} {
		if _, err := sink.Meta(ctx, ref); !stderrors.Is(err, recording.ErrNotFound) {
			t.Errorf("%s survived: %v", ref, err)
		}
	}
	for _, ref := range []recording.RunRef{freshDone, quietActive} {
		if _, err := sink.Meta(ctx, ref); err != nil {
			t.Errorf("%s was deleted: %v", ref, err)
		}
	}
}
