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

// Package recordingapi serves the run-artifact read contract (ADR 0024 §7)
// from the controller, for sinks the controller owns (S3):
//
//	GET /agentruns/{namespace}/{name}/{uid}/transcript?offset=<line>&follow=
//	GET /agentruns/{namespace}/{name}/{uid}/logs?container=<name>&offset=<byte>&line=<count>&follow=
//	GET /agentruns/{namespace}/{name}/{uid}/recording
//
// It is an in-cluster listener beside the metrics and health servers,
// behind the same authentication and authorization filter the metrics
// endpoint uses (a SubjectAccessReview on the non-resource path), with no
// Route, Ingress or browser-facing surface. Hub proxies to it and makes
// the application-scoped authorization decision itself; this server makes
// none beyond "may this caller read run artifacts at all".
//
// It never connects to an agent pod over ACP (ADR 0002): a live transcript
// follow polls the sink as the harness appends, so its latency is the
// harness's flush cadence. Logs prefer the live container log while the
// pod exists, and the saved copy once it is gone.
package recordingapi

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	certutil "k8s.io/client-go/util/cert"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/recording"
)

// Response headers of the read contract.
const (
	HeaderLogSource            = "X-Log-Source"
	HeaderLogLines             = "X-Log-Lines"
	HeaderTranscriptStatus     = "X-Transcript-Status"
	HeaderTranscriptSkipReason = "X-Transcript-Skip-Reason"

	SourceLive  = "live"
	SourceSaved = "saved"
)

// DefaultPollInterval paces a follow over the sink. It matches the
// harness's flush cadence; polling faster finds nothing new.
const DefaultPollInterval = time.Second

// maxBufferedLog bounds a non-follow log response, which is buffered to
// report its end line count in a header.
const maxBufferedLog = 64 * 1024 * 1024

// SinkSource resolves the sink to read from.
type SinkSource interface {
	Sink(ctx context.Context) (recording.ReadWriteSink, error)
}

// PodLogs streams container logs (the live source).
type PodLogs interface {
	Stream(ctx context.Context, namespace, pod string, opts *corev1.PodLogOptions) (io.ReadCloser, error)
}

// Server is the read listener. It is a manager Runnable that does not
// need leader election: every replica can serve reads.
type Server struct {
	BindAddress string
	// Sinks resolves the controller's sink.
	Sinks SinkSource
	// Client reads AgentRuns and sandbox pods (the manager's cache).
	Client client.Reader
	// PodLogs reads live container logs. Nil serves saved logs only.
	PodLogs PodLogs
	// Filter authenticates and authorizes every request; nil serves
	// unauthenticated (tests, and --metrics-secure=false installs).
	Filter metricsserver.Filter
	// CertDir/CertName/KeyName locate a serving certificate; when absent
	// a self-signed one is generated, as for the metrics server.
	CertDir, CertName, KeyName string
	// TLSOpts adjust the TLS configuration (HTTP/2 off by default).
	TLSOpts []func(*tls.Config)
	// Insecure serves plain HTTP (tests only).
	Insecure bool
	// PollInterval paces follows; DefaultPollInterval when zero.
	PollInterval time.Duration
	Log          logr.Logger
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (s *Server) NeedLeaderElection() bool { return false }

// Handler returns the read contract's routes, unfiltered.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agentruns/{namespace}/{name}/{uid}/transcript", s.transcript)
	mux.HandleFunc("GET /agentruns/{namespace}/{name}/{uid}/logs", s.logs)
	mux.HandleFunc("GET /agentruns/{namespace}/{name}/{uid}/recording", s.recording)
	return mux
}

// Start implements manager.Runnable.
func (s *Server) Start(ctx context.Context) error {
	handler := s.Handler()
	if s.Filter != nil {
		var err error
		if handler, err = s.Filter(s.Log, handler); err != nil {
			return fmt.Errorf("recording read listener filter: %w", err)
		}
	}
	ln, err := s.listen(ctx)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	s.Log.Info("Serving recording read contract", "bindAddress", ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) listen(ctx context.Context) (net.Listener, error) {
	if s.Insecure {
		return (&net.ListenConfig{}).Listen(ctx, "tcp", s.BindAddress)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, op := range s.TLSOpts {
		op(cfg)
	}
	if cfg.GetCertificate == nil && s.CertDir != "" {
		certPath := filepath.Join(s.CertDir, s.CertName)
		keyPath := filepath.Join(s.CertDir, s.KeyName)
		if _, err := os.Stat(certPath); err == nil {
			w, err := certwatcher.New(certPath, keyPath)
			if err != nil {
				return nil, err
			}
			cfg.GetCertificate = w.GetCertificate
			go func() {
				if err := w.Start(ctx); err != nil {
					s.Log.Error(err, "recording listener certificate watcher")
				}
			}()
		}
	}
	if cfg.GetCertificate == nil {
		cert, key, err := certutil.GenerateSelfSignedCertKeyWithFixtures("localhost", []net.IP{{127, 0, 0, 1}}, nil, "")
		if err != nil {
			return nil, fmt.Errorf("self-signed certificate: %w", err)
		}
		pair, err := tls.X509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.BindAddress)
	if err != nil {
		return nil, err
	}
	return tls.NewListener(ln, cfg), nil
}

// target is a resolved request: the run's identity, its CR when it still
// exists (with the same UID), and its sink.
type target struct {
	ref  recording.RunRef
	run  *konveyoriov1alpha1.AgentRun
	sink recording.ReadWriteSink
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) (*target, bool) {
	ref := recording.RunRef{Namespace: r.PathValue("namespace"), Name: r.PathValue("name"), UID: r.PathValue("uid")}
	if err := ref.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, false
	}
	t := &target{ref: ref}
	var run konveyoriov1alpha1.AgentRun
	err := s.Client.Get(r.Context(), types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, &run)
	switch {
	case err == nil && string(run.UID) == ref.UID:
		t.run = &run
	case err == nil, apierrors.IsNotFound(err):
		// Gone, or the name now belongs to a different run: the
		// recording is all there is.
	default:
		http.Error(w, "looking up the run: "+err.Error(), http.StatusServiceUnavailable)
		return nil, false
	}
	sink, err := s.Sinks.Sink(r.Context())
	if err != nil {
		http.Error(w, "recording sink: "+err.Error(), http.StatusServiceUnavailable)
		return nil, false
	}
	t.sink = sink
	return t, true
}

// state is the recording state and skip reason, from the CR while it
// exists, else from meta.json.
func (t *target) state(ctx context.Context) (recording.State, recording.SkipReason, *recording.Meta) {
	var meta *recording.Meta
	if m, err := t.sink.Meta(ctx, t.ref); err == nil {
		meta = &m
	}
	if t.run != nil && t.run.Status.Recording != nil {
		return recording.State(t.run.Status.Recording.State), recording.SkipReason(t.run.Status.Recording.SkipReason), meta
	}
	if meta != nil {
		return meta.State, meta.SkipReason, meta
	}
	return "", "", nil
}

func setStateHeaders(w http.ResponseWriter, state recording.State, skip recording.SkipReason) {
	if state != "" {
		w.Header().Set(HeaderTranscriptStatus, string(state))
	}
	if skip != "" {
		w.Header().Set(HeaderTranscriptSkipReason, string(skip))
	}
}

func queryInt(r *http.Request, key string) (int64, bool, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, true, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return n, true, nil
}

func queryBool(r *http.Request, key string) bool {
	b, _ := strconv.ParseBool(r.URL.Query().Get(key))
	return b
}

// recording serves the recording's status and meta.json.
func (s *Server) recording(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolve(w, r)
	if !ok {
		return
	}
	state, skip, meta := t.state(r.Context())
	if state == "" && meta == nil && t.run == nil {
		http.Error(w, "no such recording", http.StatusNotFound)
		return
	}
	setStateHeaders(w, state, skip)
	body := struct {
		Run    recording.RunRef                    `json:"run"`
		Status *konveyoriov1alpha1.RecordingStatus `json:"status,omitempty"`
		Meta   *recording.Meta                     `json:"meta,omitempty"`
	}{Run: t.ref, Meta: meta}
	if t.run != nil {
		body.Status = t.run.Status.Recording
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// transcript serves transcript.jsonl from a line offset, optionally
// following it until the recording is done.
func (s *Server) transcript(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolve(w, r)
	if !ok {
		return
	}
	offset, _, err := queryInt(r, "offset")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	state, skip, meta := t.state(r.Context())
	if state == "" && meta == nil && t.run == nil {
		http.Error(w, "no such recording", http.StatusNotFound)
		return
	}
	setStateHeaders(w, state, skip)
	w.Header().Set("Content-Type", "application/x-ndjson")
	if state == recording.StateSkipped {
		w.WriteHeader(http.StatusOK)
		return
	}
	s.copySaved(w, r, t, recording.StreamTranscript, offset, queryBool(r, "follow"))
}

// copySaved writes a stream from offset (in its unit) and, when following,
// keeps polling the sink until the recording is done or the client goes.
func (s *Server) copySaved(w http.ResponseWriter, r *http.Request, t *target, stream string, offset int64, follow bool) int64 {
	ctx := r.Context()
	flusher, _ := w.(http.Flusher)
	unit := recording.StreamUnit(stream)
	poll := s.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	for {
		n, err := s.copyOnce(ctx, w, t, stream, offset, unit)
		offset += n
		if err != nil && !errors.Is(err, recording.ErrNotFound) {
			s.Log.V(1).Info("recording read", "run", t.ref.String(), "stream", stream, "error", err.Error())
			return offset
		}
		if flusher != nil {
			flusher.Flush()
		}
		if !follow || s.done(ctx, t) {
			if follow {
				// One last read: the final flush may have landed between
				// the copy and the done check.
				n, _ := s.copyOnce(ctx, w, t, stream, offset, unit)
				offset += n
			}
			return offset
		}
		select {
		case <-ctx.Done():
			return offset
		case <-time.After(poll):
		}
	}
}

func (s *Server) copyOnce(ctx context.Context, w io.Writer, t *target, stream string, offset int64, unit recording.Unit) (int64, error) {
	rc, err := t.sink.ReadStream(ctx, t.ref, stream, offset)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()
	cw := &countingWriter{w: w, unit: unit}
	_, err = io.Copy(cw, rc)
	return cw.n, err
}

// done reports whether a recording will grow no further.
func (s *Server) done(ctx context.Context, t *target) bool {
	if m, err := t.sink.Meta(ctx, t.ref); err == nil && m.Terminal() {
		return true
	}
	if t.run == nil {
		return true // no CR and no terminal meta: abandoned, nothing is writing
	}
	var run konveyoriov1alpha1.AgentRun
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: t.ref.Namespace, Name: t.ref.Name}, &run); err != nil || string(run.UID) != t.ref.UID {
		return true
	}
	// A finished run whose recording the controller has settled: whatever
	// the harness flushed is all there will be.
	terminal := run.Status.Phase == konveyoriov1alpha1.AgentRunPhaseSucceeded ||
		run.Status.Phase == konveyoriov1alpha1.AgentRunPhaseFailed
	rec := run.Status.Recording
	return terminal && (rec == nil || rec.State != konveyoriov1alpha1.RecordingStateRecording)
}

type countingWriter struct {
	w    io.Writer
	unit recording.Unit
	n    int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if c.unit == recording.Lines {
		for _, b := range p[:n] {
			if b == '\n' {
				c.n++
			}
		}
	} else {
		c.n += int64(n)
	}
	return n, err
}

// livePod returns the sandbox pod whose container log can be read live,
// or nil.
func (s *Server) livePod(ctx context.Context, t *target, container string) *corev1.Pod {
	if s.PodLogs == nil || t.run == nil || t.run.Status.SandboxName == "" {
		return nil
	}
	var pod corev1.Pod
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: t.ref.Namespace, Name: t.run.Status.SandboxName}, &pod); err != nil {
		return nil
	}
	statuses := append(append([]corev1.ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, cs := range statuses {
		if cs.Name == container && (cs.State.Running != nil || cs.State.Terminated != nil) {
			return &pod
		}
	}
	return nil
}

// logs serves a container log. While the pod exists the live log is
// preferred; the saved copy is served once it is gone. The two offset
// spaces differ (the saved copy is redacted, the API has no byte offset),
// so X-Log-Source names the one being read and X-Log-Lines gives the line
// count at the end of the response — a header when the response is
// complete, a trailer when it follows — and a client crossing from live to
// saved resumes with ?line=<count>, which this resolves to the saved
// stream's byte offset. The redactor is line-preserving, so no line is
// omitted or repeated at the crossing.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	t, ok := s.resolve(w, r)
	if !ok {
		return
	}
	container := r.URL.Query().Get("container")
	if container == "" {
		container = "agent"
	}
	stream, ok := recording.LogStreamForContainer(container)
	if !ok {
		http.Error(w, fmt.Sprintf("unknown container %q", container), http.StatusBadRequest)
		return
	}
	offset, _, err := queryInt(r, "offset")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	line, byLine, err := queryInt(r, "line")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	follow := queryBool(r, "follow")
	state, skip, meta := t.state(r.Context())
	setStateHeaders(w, state, skip)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	var src io.ReadCloser
	if pod := s.livePod(r.Context(), t, container); pod != nil {
		opts := &corev1.PodLogOptions{Container: container, Follow: follow}
		rc, err := s.PodLogs.Stream(r.Context(), pod.Namespace, pod.Name, opts)
		if err == nil {
			w.Header().Set(HeaderLogSource, SourceLive)
			src = rc
		}
	}
	if src == nil {
		if state == "" && meta == nil && t.run == nil {
			http.Error(w, "no such recording", http.StatusNotFound)
			return
		}
		w.Header().Set(HeaderLogSource, SourceSaved)
		if follow {
			s.followSaved(w, r, t, stream, offset, line, byLine)
			return
		}
		rc, err := t.sink.ReadStream(r.Context(), t.ref, stream, 0)
		if err != nil && !errors.Is(err, recording.ErrNotFound) {
			http.Error(w, "reading recording: "+err.Error(), http.StatusBadGateway)
			return
		}
		if rc == nil {
			rc = io.NopCloser(eofReader{})
		}
		src = rc
	}
	defer func() { _ = src.Close() }()

	// Both sources are read from their start: the live API cannot seek,
	// and resolving ?line= needs the count from the beginning anyway.
	br := bufio.NewReaderSize(src, 64*1024)
	lines, err := skipTo(br, offset, line, byLine)
	if err != nil {
		http.Error(w, "reading log: "+err.Error(), http.StatusBadGateway)
		return
	}
	if !follow {
		body, err := io.ReadAll(io.LimitReader(br, maxBufferedLog))
		if err != nil {
			http.Error(w, "reading log: "+err.Error(), http.StatusBadGateway)
			return
		}
		lines += countLines(body)
		w.Header().Set(HeaderLogLines, strconv.FormatInt(lines, 10))
		_, _ = w.Write(body)
		return
	}
	w.Header().Set("Trailer", HeaderLogLines)
	cw := &countingWriter{w: flushWriter{w}, unit: recording.Lines}
	_, _ = io.Copy(cw, br)
	w.Header().Set(HeaderLogLines, strconv.FormatInt(lines+cw.n, 10))
}

// followSaved follows a saved log, reporting its line count in a trailer.
func (s *Server) followSaved(w http.ResponseWriter, r *http.Request, t *target, stream string, offset, line int64, byLine bool) {
	rc, err := t.sink.ReadStream(r.Context(), t.ref, stream, 0)
	var lines int64
	if err == nil {
		br := bufio.NewReader(rc)
		lines, err = skipToCount(br, offset, line, byLine, &offset)
		_ = rc.Close()
	}
	if err != nil && !errors.Is(err, recording.ErrNotFound) {
		http.Error(w, "reading recording: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Trailer", HeaderLogLines)
	lw := &lineCounter{w: w}
	s.copySaved(lw, r, t, stream, offset, true)
	w.Header().Set(HeaderLogLines, strconv.FormatInt(lines+lw.n, 10))
}

// lineCounter counts the lines written through an http.ResponseWriter
// while keeping it flushable.
type lineCounter struct {
	w http.ResponseWriter
	n int64
}

func (l *lineCounter) Header() http.Header  { return l.w.Header() }
func (l *lineCounter) WriteHeader(code int) { l.w.WriteHeader(code) }
func (l *lineCounter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	l.n += countLines(p[:n])
	return n, err
}
func (l *lineCounter) Flush() {
	if f, ok := l.w.(http.Flusher); ok {
		f.Flush()
	}
}

// skipTo advances br to a byte offset or, by line, to the start of a line,
// returning the number of lines skipped.
func skipTo(br *bufio.Reader, offset, line int64, byLine bool) (int64, error) {
	var ignored int64
	return skipToCount(br, offset, line, byLine, &ignored)
}

// skipToCount is skipTo that also reports the byte offset reached.
func skipToCount(br *bufio.Reader, offset, line int64, byLine bool, at *int64) (int64, error) {
	var lines, bytesRead int64
	for {
		if byLine && lines >= line {
			break
		}
		if !byLine && bytesRead >= offset {
			break
		}
		b, err := br.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return lines, err
		}
		bytesRead++
		if b == '\n' {
			lines++
		}
	}
	*at = bytesRead
	return lines, nil
}

func countLines(p []byte) int64 {
	var n int64
	for _, b := range p {
		if b == '\n' {
			n++
		}
	}
	return n
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }
