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
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
)

// DefaultRecordingReapInterval paces the reaper's walk of the sink.
const DefaultRecordingReapInterval = 10 * time.Minute

var (
	recordingsReaped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agentic_recordings_reaped_total",
		Help: "Run recordings deleted from the sink after their TTL (ADR 0024).",
	})
	recordingReapErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agentic_recording_reap_errors_total",
		Help: "Errors the recording reaper met listing, reading or deleting recordings.",
	})
	recordingsHeld = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "agentic_recordings",
		Help: "Run recordings the sink held at the reaper's last pass.",
	})
)

func init() {
	metrics.Registry.MustRegister(recordingsReaped, recordingReapErrors, recordingsHeld)
}

// RecordingSinks resolves the controller's sink.
type RecordingSinks interface {
	Sink(ctx context.Context) (recording.ReadWriteSink, error)
}

// RecordingReaper deletes expired recordings (ADR 0024 §8). The controller
// is the sole deletion authority on every sink, and recordings outlive
// their AgentRuns, so the reaper walks the sink rather than the API: it
// lists every recording, reads each meta.json for its expiry, and consults
// the cluster only to protect a run that is still active.
//
// It is leader-elected: one reaper per install.
type RecordingReaper struct {
	Sinks RecordingSinks
	// Reader confirms a run's existence against the API server, uncached:
	// a cache miss is not a safe deletion signal.
	Reader   client.Reader
	Interval time.Duration
	Now      func() time.Time
	Log      logr.Logger
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (r *RecordingReaper) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable.
func (r *RecordingReaper) Start(ctx context.Context) error {
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultRecordingReapInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := r.Reap(ctx); err != nil {
			r.Log.Error(err, "recording reaper pass failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Reap makes one pass and returns how many recordings it deleted. One
// recording's failure does not stop the pass; a partially deleted
// recording keeps its meta.json and is retried next time.
func (r *RecordingReaper) Reap(ctx context.Context) (int, error) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	sink, err := r.Sinks.Sink(ctx)
	if err != nil {
		recordingReapErrors.Inc()
		return 0, err
	}
	refs, err := sink.List(ctx)
	if err != nil {
		recordingReapErrors.Inc()
		return 0, err
	}
	recordingsHeld.Set(float64(len(refs)))

	deleted := 0
	for _, ref := range refs {
		if ctx.Err() != nil {
			return deleted, ctx.Err()
		}
		due, err := r.due(ctx, sink, ref, now())
		if err != nil {
			recordingReapErrors.Inc()
			r.Log.V(1).Info("skipping recording this pass", "run", ref.String(), "error", err.Error())
			continue
		}
		if !due {
			continue
		}
		if err := sink.Delete(ctx, ref); err != nil {
			recordingReapErrors.Inc()
			r.Log.Info("deleting expired recording failed; will retry", "run", ref.String(), "error", err.Error())
			continue
		}
		recordingsReaped.Inc()
		deleted++
		r.Log.Info("deleted expired recording", "run", ref.String())
	}
	return deleted, nil
}

// due decides one recording. Done, not quiet (ADR 0024 §6): a prefix
// whose run still exists and has not finished is never touched, however
// stale its flushes. Otherwise a recording is due once its last durable
// flush plus its TTL has passed — whether its meta.json reached a terminal
// state or it was abandoned (non-terminal, and its run gone or finished).
func (r *RecordingReaper) due(ctx context.Context, sink recording.Sink, ref recording.RunRef, now time.Time) (bool, error) {
	active, exists, err := r.runState(ctx, ref)
	if err != nil {
		return false, err
	}
	if active {
		return false, nil
	}
	meta, err := sink.Meta(ctx, ref)
	if stderrors.Is(err, recording.ErrNotFound) {
		// Chunks with no meta.json: the harness never made its first
		// write durable, and the run is gone or finished. No TTL exists
		// for it and no other component will ever remove it.
		return !exists, nil
	}
	if err != nil {
		return false, err
	}
	return !now.Before(meta.ExpiresAt()), nil
}

// runState reports whether the recording's own run (same UID) exists, and
// whether it is still active.
func (r *RecordingReaper) runState(ctx context.Context, ref recording.RunRef) (active, exists bool, err error) {
	var run konveyoriov1alpha1.AgentRun
	err = r.Reader.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, &run)
	switch {
	case errors.IsNotFound(err):
		return false, false, nil
	case err != nil:
		return false, false, err
	case string(run.UID) != ref.UID:
		// The name was reused by a different run; this recording's run
		// is gone.
		return false, false, nil
	}
	return !isTerminalPhase(run.Status.Phase), true, nil
}
