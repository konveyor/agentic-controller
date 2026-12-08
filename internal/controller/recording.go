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
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
	recordinghub "github.com/konveyor/agentic-controller/recording/hub"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"
)

const (
	// DefaultRecordingTTL is how long a done recording is kept when neither
	// the run nor --recording-ttl says otherwise (ADR 0024 §8).
	DefaultRecordingTTL = 30 * 24 * time.Hour

	// recordingRelayVolumeName / recordingRelayDir carry the skill-loader's
	// own log to the harness: the loader tees its output here, the agent
	// container mounts it read-only and relays the finished file to the
	// sink at startup (ADR 0024 §1). A path of its own rather than under
	// /run/konveyor, whose params ConfigMap mount is read-only.
	recordingRelayVolumeName = "konveyor-recording"
	recordingRelayDir        = "/opt/konveyor-recording"

	// annotationAgentRunUID carries the run's UID onto the sandbox pod, so
	// the harness learns its full RunRef through the downward API.
	annotationAgentRunUID = "konveyor.io/agentrun-uid"

	// recordingSecretSuffix names the per-run copy of the sink's harness
	// credential. Pods cannot reference a Secret across namespaces, so the
	// controller projects the harness's credential into the run's own,
	// owned by the run and deleted with it.
	recordingSecretSuffix = "-recording"
)

// skillLoaderLogPath is where the loader tees its output when recording.
var skillLoaderLogPath = recordingRelayDir + "/" + recording.StreamSkillLoaderLog

// SinkProvider resolves the controller's configured sink: its type, the
// Secret holding its endpoint and credentials, and the controller's own
// client for it. The Secret is re-read at most once per cacheFor, so a
// rotated credential takes effect without a restart.
type SinkProvider struct {
	Type   recording.SinkType
	Secret types.NamespacedName
	Reader client.Reader

	// newSink builds the controller's sink from its configuration;
	// overridable in tests.
	newSink func(recording.S3Config) (recording.ReadWriteSink, error)

	mu       sync.Mutex
	cached   recording.ReadWriteSink
	cachedRV string
	readAt   time.Time
}

const sinkCacheFor = time.Minute

// NewSinkProvider returns a provider for a sink of type t configured by the
// Secret at ref.
func NewSinkProvider(t recording.SinkType, ref types.NamespacedName, reader client.Reader) *SinkProvider {
	return &SinkProvider{Type: t, Secret: ref, Reader: reader}
}

// NewStaticSinkProvider wraps an already-built sink (tests, and callers
// that configure the sink some other way). The harness's projected
// credential still comes from the Secret, when one is named.
func NewStaticSinkProvider(t recording.SinkType, sink recording.ReadWriteSink) *SinkProvider {
	return &SinkProvider{Type: t, cached: sink, readAt: time.Now().Add(100 * 365 * 24 * time.Hour)}
}

// Configured reports whether a sink is configured at all.
func (p *SinkProvider) Configured() bool { return p != nil && p.Type != recording.SinkNone }

func (p *SinkProvider) secretData(ctx context.Context) (map[string][]byte, string, error) {
	var s corev1.Secret
	if err := p.Reader.Get(ctx, p.Secret, &s); err != nil {
		return nil, "", fmt.Errorf("reading recording sink Secret %s: %w", p.Secret, err)
	}
	return s.Data, s.ResourceVersion, nil
}

// Sink returns the controller's handle on the sink: the reaper deletes
// through it, the read listener reads through it, and salvage appends
// through it.
func (p *SinkProvider) Sink(ctx context.Context) (recording.ReadWriteSink, error) {
	if !p.Configured() {
		return nil, fmt.Errorf("no recording sink configured")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cached != nil && time.Since(p.readAt) < sinkCacheFor {
		return p.cached, nil
	}
	if p.Reader == nil {
		if p.cached != nil {
			return p.cached, nil
		}
		return nil, fmt.Errorf("recording sink provider has no reader")
	}
	data, rv, err := p.secretData(ctx)
	if err != nil {
		if p.cached != nil {
			return p.cached, nil // keep serving with the last good credential
		}
		return nil, err
	}
	if p.cached != nil && rv == p.cachedRV {
		p.readAt = time.Now()
		return p.cached, nil
	}
	s, err := p.build(data)
	if err != nil {
		if p.cached != nil {
			return p.cached, nil // an invalid rotation keeps the last good sink
		}
		return nil, err
	}
	p.cached, p.cachedRV, p.readAt = s, rv, time.Now()
	return s, nil
}

// build makes the controller's sink from the sink Secret.
func (p *SinkProvider) build(data map[string][]byte) (recording.ReadWriteSink, error) {
	switch p.Type {
	case recording.SinkS3:
		cfg, err := recording.S3ConfigFromSecret(data, false)
		if err != nil {
			return nil, err
		}
		if p.newSink != nil {
			return p.newSink(cfg)
		}
		return recordings3.NewFromConfig(cfg)
	case recording.SinkHub:
		cfg, err := recording.HubConfigFromSecret(data, false)
		if err != nil {
			return nil, err
		}
		return recordinghub.NewFromConfig(cfg)
	default:
		return nil, fmt.Errorf("recording sink %q is not supported by this controller", p.Type)
	}
}

// runProjection is what a recorded run receives of the sink
// configuration: the values for its own credential Secret (keyed by the
// environment variable each becomes) and its recording's key prefix.
type runProjection struct {
	data   map[string][]byte
	env    []string
	prefix string
}

// projection reads the sink Secret for what a run is handed. Never the
// controller's own credential when a narrower writer credential exists —
// and on the Hub sink never at all: a run writes with its own HUB_TOKEN,
// or the optional writer token.
func (p *SinkProvider) projection(ctx context.Context) (runProjection, error) {
	data, _, err := p.secretData(ctx)
	if err != nil {
		return runProjection{}, err
	}
	switch p.Type {
	case recording.SinkS3:
		cfg, err := recording.S3ConfigFromSecret(data, true)
		if err != nil {
			return runProjection{}, err
		}
		return runProjection{
			data: map[string][]byte{
				recording.EnvS3Endpoint:        []byte(cfg.Endpoint),
				recording.EnvS3Bucket:          []byte(cfg.Bucket),
				recording.EnvS3Region:          []byte(cfg.Region),
				recording.EnvS3Prefix:          []byte(cfg.Prefix),
				recording.EnvS3Insecure:        []byte(strconv.FormatBool(cfg.Insecure)),
				recording.EnvS3AccessKeyID:     []byte(cfg.AccessKeyID),
				recording.EnvS3SecretAccessKey: []byte(cfg.SecretAccessKey),
			},
			env: []string{
				recording.EnvS3Endpoint, recording.EnvS3Bucket, recording.EnvS3Region, recording.EnvS3Prefix,
				recording.EnvS3Insecure, recording.EnvS3AccessKeyID, recording.EnvS3SecretAccessKey,
			},
			prefix: cfg.Prefix,
		}, nil
	case recording.SinkHub:
		cfg, err := recording.HubConfigFromSecret(data, true)
		if err != nil {
			return runProjection{}, err
		}
		return runProjection{
			data: map[string][]byte{
				recording.EnvHubURL:   []byte(cfg.URL),
				recording.EnvHubToken: []byte(cfg.Token),
			},
			env: []string{recording.EnvHubURL, recording.EnvHubToken},
		}, nil
	default:
		return runProjection{}, fmt.Errorf("recording sink %q cannot be projected into a run", p.Type)
	}
}

// recordingDecision is the gate (ADR 0024 §3, §4): whether a run is
// recorded, and if not, why. It is evaluated by the controller from the
// run's own spec, so a skipped run is known to be skipped without the
// harness — and so never salvaged.
func recordingDecision(run *konveyoriov1alpha1.AgentRun, sink *SinkProvider) (konveyoriov1alpha1.RecordingState, konveyoriov1alpha1.RecordingSkipReason) {
	switch {
	case !sink.Configured():
		return konveyoriov1alpha1.RecordingStateSkipped, konveyoriov1alpha1.RecordingSkipNoSink
	case run.Spec.Recording != nil && run.Spec.Recording.Enabled != nil && !*run.Spec.Recording.Enabled:
		return konveyoriov1alpha1.RecordingStateSkipped, konveyoriov1alpha1.RecordingSkipDisabled
	case effectiveMode(run.Spec.Execution) == konveyoriov1alpha1.ExecutionModeApprove:
		return konveyoriov1alpha1.RecordingStateSkipped, konveyoriov1alpha1.RecordingSkipApproveMode
	case run.Spec.Execution != nil && run.Spec.Execution.AskUser:
		return konveyoriov1alpha1.RecordingStateSkipped, konveyoriov1alpha1.RecordingSkipAskUser
	}
	return konveyoriov1alpha1.RecordingStateRecording, ""
}

// recordingTTL is the run's recording retention.
func (r *AgentRunReconciler) recordingTTL(run *konveyoriov1alpha1.AgentRun) time.Duration {
	if run.Spec.Recording != nil && run.Spec.Recording.TTLSeconds != nil {
		return time.Duration(*run.Spec.Recording.TTLSeconds) * time.Second
	}
	if r.RecordingTTL > 0 {
		return r.RecordingTTL
	}
	return DefaultRecordingTTL
}

func runRef(run *konveyoriov1alpha1.AgentRun) recording.RunRef {
	return recording.RunRef{Namespace: run.Namespace, Name: run.Name, UID: string(run.UID)}
}

// recordingPlan is what createSandbox needs to wire a run for recording.
type recordingPlan struct {
	status *konveyoriov1alpha1.RecordingStatus
	// env is the managed recording environment for the agent container,
	// always emitted (an empty sink when the run is skipped) so neither
	// spec.env nor envFrom can redirect a run's writes.
	env []corev1.EnvVar
	// recorded is true when the run gets a recorder.
	recorded bool
}

// unrecordedPlan is a plan that gives the run no recorder: the managed
// environment names an empty sink, so neither spec.env nor envFrom can
// switch one on.
func unrecordedPlan(state konveyoriov1alpha1.RecordingState, reason konveyoriov1alpha1.RecordingSkipReason) *recordingPlan {
	return &recordingPlan{
		status: &konveyoriov1alpha1.RecordingStatus{State: state, SkipReason: reason},
		env:    []corev1.EnvVar{{Name: recording.EnvSink, Value: ""}},
	}
}

// planRecording decides the run's recording and, for a recorded run,
// projects the harness's sink credential into the run's namespace.
func (r *AgentRunReconciler) planRecording(ctx context.Context, run *konveyoriov1alpha1.AgentRun) (*recordingPlan, error) {
	state, reason := recordingDecision(run, r.Recording)
	plan := unrecordedPlan(state, reason)
	if state != konveyoriov1alpha1.RecordingStateRecording {
		return plan, nil
	}

	ttl := r.recordingTTL(run)
	ttlSeconds := int64(ttl / time.Second)
	plan.status.TTLSeconds = &ttlSeconds

	proj, err := r.Recording.projection(ctx)
	if err != nil {
		return nil, err
	}

	secretName := run.Name + recordingSecretSuffix
	if err := r.projectRecordingSecret(ctx, run, secretName, proj.data); err != nil {
		return nil, fmt.Errorf("projecting recording credential: %w", err)
	}

	fromSecret := func(key string) corev1.EnvVar {
		return corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
			Key:                  key,
		}}}
	}
	fieldRef := func(name, path string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}}
	}
	plan.env = []corev1.EnvVar{
		{Name: recording.EnvSink, Value: string(r.Recording.Type)},
		// The harness learns its own identity through the downward API
		// (ADR 0024 §5): namespace and the run's name and UID, which the
		// controller stamps on the pod template.
		fieldRef(recording.EnvRunNamespace, "metadata.namespace"),
		fieldRef(recording.EnvRunName, fmt.Sprintf("metadata.labels['%s']", labelAgentRun)),
		fieldRef(recording.EnvRunUID, fmt.Sprintf("metadata.annotations['%s']", annotationAgentRunUID)),
		{Name: recording.EnvTTLSeconds, Value: strconv.FormatInt(ttlSeconds, 10)},
		{Name: recording.EnvSkillLoaderLog, Value: skillLoaderLogPath},
	}
	for _, key := range proj.env {
		plan.env = append(plan.env, fromSecret(key))
	}
	plan.status.Location = &konveyoriov1alpha1.RecordingLocation{
		Sink:   string(r.Recording.Type),
		Prefix: proj.prefix + runRef(run).Dir(),
	}
	plan.recorded = true
	return plan, nil
}

// projectRecordingSecret creates the run's copy of the harness's sink
// credential. Create-only, like the ACP key Secret: the controller has no
// update verb on Secrets, and a copy this run already made (an earlier
// attempt at createSandbox) is kept as is. A same-named Secret the run
// does not control — a user's, or one a deleted predecessor with the same
// name still owns pending garbage collection — is never adopted or
// overwritten.
func (r *AgentRunReconciler) projectRecordingSecret(
	ctx context.Context, run *konveyoriov1alpha1.AgentRun, name string, data map[string][]byte,
) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: run.Namespace,
			Labels:    map[string]string{labelManagedBy: managedByLabel, labelAgentRun: run.Name},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if err := ctrl.SetControllerReference(run, secret, r.Scheme); err != nil {
		return err
	}
	err := r.Create(ctx, secret)
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var reader client.Reader = r.Client
	if r.apiReader != nil {
		reader = r.apiReader
	}
	var existing corev1.Secret
	if err := reader.Get(ctx, client.ObjectKeyFromObject(secret), &existing); err != nil {
		return err
	}
	if !metav1.IsControlledBy(&existing, run) {
		return fmt.Errorf("secret %s/%s exists and is not owned by this run", run.Namespace, name)
	}
	return nil
}

// recordingRelayVolume is the emptyDir that carries the skill-loader's log
// to the harness. Small: it holds one init container's output.
func recordingRelayVolume() (corev1.Volume, corev1.VolumeMount, corev1.VolumeMount) {
	v := corev1.Volume{
		Name: recordingRelayVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			SizeLimit: resource.NewQuantity(64*1024*1024, resource.BinarySI), // 64Mi
		}},
	}
	loader := corev1.VolumeMount{Name: recordingRelayVolumeName, MountPath: recordingRelayDir}
	agent := corev1.VolumeMount{Name: recordingRelayVolumeName, MountPath: recordingRelayDir, ReadOnly: true}
	return v, loader, agent
}

// isManagedRecordingEnv reports whether name is a controller-managed
// recording variable, which a user copy may never override.
func isManagedRecordingEnv(name string) bool {
	return slices.Contains(recording.ManagedEnv, name)
}

// settleRecording is the backstop (ADR 0024 §2, §8), applied in one place
// — patchRunStatus — whenever a run is terminal, however it got there. A
// run whose recording started and that is not reported complete ends
// incomplete, with a gap covering what nobody recorded. A skipped run
// stays skipped. The controller never reads the sink to decide this: the
// harness's report arrives in the termination message, the channel it
// already uses.
func (r *AgentRunReconciler) settleRecording(run *konveyoriov1alpha1.AgentRun) {
	rec := run.Status.Recording
	if rec == nil || rec.State != konveyoriov1alpha1.RecordingStateRecording {
		return
	}
	end := metav1.Now()
	if run.Status.CompletionTime != nil {
		end = *run.Status.CompletionTime
	}

	report, ok := recordingReport(run.Status.TerminationData)
	switch {
	case ok && report.State == recording.StateSkipped:
		// The harness gated itself on its effective configuration (for
		// example ask_user switched on through the environment); nothing
		// was recorded, and nothing may be salvaged.
		rec.State = konveyoriov1alpha1.RecordingStateSkipped
		rec.SkipReason = konveyoriov1alpha1.RecordingSkipReason(report.SkipReason)
		rec.Gaps, rec.GapCount, rec.ExpiresAt = nil, 0, nil
		return
	case ok && (report.State == recording.StateComplete || report.State == recording.StateIncomplete):
		rec.State = konveyoriov1alpha1.RecordingState(report.State)
		rec.Gaps = apiGaps(report.Gaps)
		rec.GapCount = int32(max(report.GapCount, len(report.Gaps)))
	default:
		// No report: the harness was killed, evicted or never started.
		from := run.CreationTimestamp
		if run.Status.StartTime != nil {
			from = *run.Status.StartTime
		}
		if ok && report.LastFlush != nil {
			from = metav1.NewTime(*report.LastFlush)
		}
		rec.State = konveyoriov1alpha1.RecordingStateIncomplete
		rec.Gaps = append(rec.Gaps, konveyoriov1alpha1.RecordingGap{
			From: from, To: end, Reason: recording.GapHarnessLost,
		})
		rec.GapCount = int32(len(rec.Gaps))
	}
	if len(rec.Gaps) > recording.MaxReportedGaps {
		rec.Gaps = rec.Gaps[:recording.MaxReportedGaps]
	}
	ttl := r.recordingTTL(run)
	if rec.TTLSeconds != nil {
		ttl = time.Duration(*rec.TTLSeconds) * time.Second
	}
	expires := metav1.NewTime(end.Add(ttl))
	rec.ExpiresAt = &expires
}

// recordingReport extracts the harness's recording report from the
// termination message, if it carried one.
func recordingReport(td *runtime.RawExtension) (recording.Report, bool) {
	if td == nil || len(td.Raw) == 0 {
		return recording.Report{}, false
	}
	var blob map[string]json.RawMessage
	if json.Unmarshal(td.Raw, &blob) != nil {
		return recording.Report{}, false
	}
	part, ok := blob[recording.TerminationKey]
	if !ok {
		return recording.Report{}, false
	}
	var rep recording.Report
	if json.Unmarshal(part, &rep) != nil || rep.State == "" {
		return recording.Report{}, false
	}
	return rep, true
}

func apiGaps(gaps []recording.Gap) []konveyoriov1alpha1.RecordingGap {
	if len(gaps) == 0 {
		return nil
	}
	slices.SortStableFunc(gaps, func(a, b recording.Gap) int { return a.From.Compare(b.From) })
	out := make([]konveyoriov1alpha1.RecordingGap, 0, len(gaps))
	for _, g := range gaps {
		out = append(out, konveyoriov1alpha1.RecordingGap{
			From: metav1.NewTime(g.From), To: metav1.NewTime(g.To),
			Stream: g.Stream, Reason: g.Reason, Salvaged: g.Salvaged,
		})
	}
	return out
}
