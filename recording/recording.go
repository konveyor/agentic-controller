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

// Package recording is the run-artifact contract of ADR 0024: the layout
// of a recording in a sink, its meta.json, the transcript line shapes, the
// pluggable Sink interface, and the configuration the controller projects
// into a run's Sandbox for the harness.
//
// It is shared by the controller (status, salvage, read listener, reaper)
// and the harness (the recorder), which live in separate Go modules; this
// package depends on the standard library only, so importing it costs a
// consumer nothing. Sink implementations live in subpackages.
package recording

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"
)

// SchemaVersion is the meta.json schema version this package writes. A
// reader that meets a newer version still reads the fields it knows: the
// schema only ever grows (ADR 0024 open question 7 — the policy chosen
// here is additive evolution, with a version bump reserved for a change
// an old reader would misinterpret).
const SchemaVersion = 1

// State is a recording's state, on AgentRun.status.recording.state and in
// meta.json.
type State string

const (
	// StateRecording: the run is active and its recorder is writing.
	StateRecording State = "recording"
	// StateComplete: every frame the run produced was durably recorded —
	// no gaps and no write failures.
	StateComplete State = "complete"
	// StateIncomplete: the recording ended with a gap, a write failure, or
	// without its recorder ever reporting completion.
	StateIncomplete State = "incomplete"
	// StateSkipped: the run was deliberately not recorded; SkipReason says
	// why. "Not recorded" is never confused with "recorded and empty".
	StateSkipped State = "skipped"
)

// Terminal reports whether the state is final.
func (s State) Terminal() bool {
	return s == StateComplete || s == StateIncomplete || s == StateSkipped
}

// SkipReason says why a run was not recorded.
type SkipReason string

const (
	// SkipApproveMode: the run's supervision mode is approve; its
	// semantics depend on a human answering, so it is gated (ADR 0024 §3).
	SkipApproveMode SkipReason = "approveMode"
	// SkipAskUser: the run mounts the ask_user tool; gated likewise.
	SkipAskUser SkipReason = "askUser"
	// SkipDisabled: the run opted out with spec.recording.enabled=false.
	SkipDisabled SkipReason = "disabled"
	// SkipNoSink: the controller has no sink configured.
	SkipNoSink SkipReason = "noSink"
)

// Stream names. Each is also the file name of the stream's logical
// (compacted) object in the artifact layout (ADR 0024 §6).
const (
	StreamTranscript     = "transcript.jsonl"
	StreamAgentLog       = "agent.log"
	StreamSkillLoaderLog = "skill-loader.log"
)

// MetaFile is the name of a recording's self-describing state object.
const MetaFile = "meta.json"

// Streams lists every stream a recording may hold, in display order.
var Streams = []string{StreamTranscript, StreamAgentLog, StreamSkillLoaderLog}

// Unit is what a stream's offsets count.
type Unit int

const (
	// Bytes: log streams resume by byte offset.
	Bytes Unit = iota
	// Lines: the transcript resumes by line offset.
	Lines
)

// StreamUnit returns the offset unit of a stream.
func StreamUnit(stream string) Unit {
	if stream == StreamTranscript {
		return Lines
	}
	return Bytes
}

// ValidStream reports whether name is one of the contract's streams.
func ValidStream(name string) bool {
	return slices.Contains(Streams, name)
}

// LogStreamForContainer maps a container name, as the read contract's
// ?container= parameter carries it, to its log stream.
func LogStreamForContainer(container string) (string, bool) {
	switch container {
	case "", "agent":
		return StreamAgentLog, true
	case "skill-loader":
		return StreamSkillLoaderLog, true
	}
	return "", false
}

// RunRef identifies one AgentRun for the life of its recording, which
// outlives the CR: the UID keeps a recreated run with a recycled name
// from colliding with its predecessor.
type RunRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

// String renders the ref for logs.
func (r RunRef) String() string {
	return fmt.Sprintf("%s/%s (%s)", r.Namespace, r.Name, r.UID)
}

// Validate rejects a ref that cannot name a prefix: an empty field, or one
// that could escape its directory.
func (r RunRef) Validate() error {
	for field, v := range map[string]string{"namespace": r.Namespace, "name": r.Name, "uid": r.UID} {
		if v == "" {
			return fmt.Errorf("run %s is empty", field)
		}
		if strings.ContainsAny(v, "/\\") || v == "." || v == ".." {
			return fmt.Errorf("run %s %q is not a valid path segment", field, v)
		}
	}
	return nil
}

// Dir is the run's directory relative to the sink prefix:
// agentruns/<namespace>/<run-name>-<uid>/ (ADR 0024 §6).
func (r RunRef) Dir() string {
	return path.Join(RootDir, r.Namespace, r.Name+"-"+r.UID) + "/"
}

// RootDir is the reserved top-level directory every recording lives
// under. On the Hub sink it is the prefix contract Hub's own janitor must
// treat as not its own (ADR 0024 §8).
const RootDir = "agentruns"

// uidLen is the length of a Kubernetes UID (an RFC 4122 UUID).
const uidLen = 36

// ParseDir is the inverse of Dir: it recovers a RunRef from a directory
// path relative to the sink prefix, with or without a trailing slash.
func ParseDir(dir string) (RunRef, bool) {
	parts := strings.Split(strings.Trim(dir, "/"), "/")
	if len(parts) != 3 || parts[0] != RootDir {
		return RunRef{}, false
	}
	leaf := parts[2]
	// Run names may contain '-', UIDs have a fixed length: split there.
	if len(leaf) < uidLen+2 || leaf[len(leaf)-uidLen-1] != '-' {
		return RunRef{}, false
	}
	ref := RunRef{
		Namespace: parts[1],
		Name:      leaf[:len(leaf)-uidLen-1],
		UID:       leaf[len(leaf)-uidLen:],
	}
	if ref.Validate() != nil {
		return RunRef{}, false
	}
	return ref, true
}

// Gap is an interval the recording does not cover. In the transcript it
// is written in-stream, so a viewer can tell "nothing happened" from
// "nobody was watching"; meta.json and the AgentRun status carry the same
// list.
type Gap struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Stream names the stream the gap is in, when it is not the
	// transcript.
	Stream string `json:"stream,omitempty"`
	// Reason is a short machine-oriented cause: dropped, queueFull,
	// writeFailed, finalSuffix, harnessLost.
	Reason string `json:"reason,omitempty"`
	// Salvaged marks a gap the controller backfilled from the raw pod log.
	// Salvaged content is unredacted by construction (ADR 0024 §9).
	Salvaged bool `json:"salvaged,omitempty"`
}

// Gap reasons.
const (
	GapDropped     = "dropped"     // an upstream fan-out dropped frames
	GapQueueFull   = "queueFull"   // the recorder's own buffer overflowed
	GapWriteFailed = "writeFailed" // a chunk could not be made durable
	GapFinalSuffix = "finalSuffix" // frames after the last recorded one never arrived
	GapHarnessLost = "harnessLost" // the harness ended without finalizing
)

// Line is one line of transcript.jsonl: either a received frame stamped
// with its receive time, or an in-stream gap marker.
type Line struct {
	T     *time.Time      `json:"t,omitempty"`
	Frame json.RawMessage `json:"frame,omitempty"`
	Gap   *Gap            `json:"gap,omitempty"`
}

// Meta is meta.json: the bucket's self-describing copy of what
// AgentRun.status.recording reports, so the bucket is interpretable
// without the cluster. It is durable before the first chunk is written
// and rewritten atomically at every flush.
type Meta struct {
	SchemaVersion int        `json:"schemaVersion"`
	Run           RunRef     `json:"run"`
	State         State      `json:"state"`
	SkipReason    SkipReason `json:"skipReason,omitempty"`
	Gaps          []Gap      `json:"gaps,omitempty"`
	// StartedAt is when the recorder began.
	StartedAt time.Time `json:"startedAt"`
	// LastFlush is the time of the last durable flush. Once the recording
	// is terminal, it plus TTLSeconds is the recording's expiry.
	LastFlush time.Time `json:"lastFlush"`
	// EndedAt is when the recording reached a terminal state.
	EndedAt *time.Time `json:"endedAt,omitempty"`
	// TTLSeconds is how long the recording is kept after it is done. It
	// rides with the data so a reaper never needs the CR.
	TTLSeconds int64 `json:"ttlSeconds"`
	// Streams is each stream's durable length at the last flush, in its
	// own unit (lines for the transcript, bytes for logs).
	Streams map[string]int64 `json:"streams,omitempty"`
	// Compacted lists the streams whose chunk sequence was compacted into
	// the single logical object. Readers prefer that object for these.
	Compacted []string `json:"compacted,omitempty"`
	// WriteFailures counts chunks that never became durable.
	WriteFailures int `json:"writeFailures,omitempty"`
	// Salvaged records that the controller's one salvage pass ran, so a
	// retried reconcile never appends the same tail twice.
	Salvaged bool `json:"salvaged,omitempty"`
}

// Terminal reports whether the recording reached a final state.
func (m *Meta) Terminal() bool { return m.State.Terminal() }

// ExpiresAt is when a done recording may be reaped: its last durable flush
// plus its TTL (ADR 0024 §6).
func (m *Meta) ExpiresAt() time.Time {
	return m.LastFlush.Add(time.Duration(m.TTLSeconds) * time.Second)
}

// IsCompacted reports whether stream has a compacted object.
func (m *Meta) IsCompacted(stream string) bool {
	return slices.Contains(m.Compacted, stream)
}

// Verdict is the recording's terminal state from its gaps and failures: a
// recording is complete only when it has neither (ADR 0024 §1).
func Verdict(gaps []Gap, writeFailures int) State {
	if len(gaps) == 0 && writeFailures == 0 {
		return StateComplete
	}
	return StateIncomplete
}

// ErrNotFound is returned when a recording or stream does not exist.
var ErrNotFound = errors.New("recording not found")

// ErrCompaction wraps a Finalize error that left the recording's terminal
// meta.json durable but did not compact every stream. The recording's
// state is settled; the chunk sequence stays readable.
var ErrCompaction = errors.New("compaction incomplete")

// ErrOffsetAhead is returned by Append when the caller's expected offset
// is past the stream's durable length: the caller lost track of what is
// durable and must resynchronise rather than leave a hole.
var ErrOffsetAhead = errors.New("append offset is past the stream's durable length")

// Sink is the pluggable persistence boundary (ADR 0024 §5).
// Implementations are responsible for durability; callers are responsible
// for ordering. The harness exercises Open, WriteMeta, Append and
// Finalize; the controller's reaper exercises List, Meta and Delete —
// deletion authority is the controller's on every sink.
type Sink interface {
	// Open returns a writer for one named stream of one run. Calling Open
	// again for a stream that already has content resumes it.
	Open(ctx context.Context, run RunRef, stream string) (StreamWriter, error)
	// WriteMeta atomically replaces the run's meta.json. The recorder
	// writes it before the first chunk and at every flush.
	WriteMeta(ctx context.Context, run RunRef, meta Meta) error
	// Finalize writes the run's terminal meta.json, then may compact. A
	// compaction failure leaves the chunk sequence as the source of truth.
	Finalize(ctx context.Context, run RunRef, meta Meta) error
	// Delete removes every artifact belonging to a run. meta.json goes
	// last, so a partially deleted prefix stays discoverable.
	Delete(ctx context.Context, run RunRef) error
	// List returns every recording the sink holds (every prefix with a
	// meta.json).
	List(ctx context.Context) ([]RunRef, error)
	// Meta returns a recording's durable meta.json, or ErrNotFound.
	Meta(ctx context.Context, run RunRef) (Meta, error)
}

// StreamWriter appends to one stream.
type StreamWriter interface {
	// Append durably adds one chunk at the caller's expected current
	// offset and returns the offset immediately after it: bytes for logs,
	// lines for the transcript. An append whose at is less than the
	// stream's durable length is a retry of an already-durable chunk: it
	// writes nothing and returns the current length. Transcript chunks
	// must end on a line boundary.
	Append(ctx context.Context, at int64, chunk []byte) (offset int64, err error)
	// Length is the stream's durable length as this writer knows it.
	Length() int64
	Close() error
}

// Source serves the read contract (ADR 0024 §7) from a sink.
type Source interface {
	// ReadStream returns the stream's content from offset (in the
	// stream's unit) to its current durable end, or ErrNotFound.
	ReadStream(ctx context.Context, run RunRef, stream string, offset int64) (io.ReadCloser, error)
}

// ReadWriteSink is a sink the controller can both serve and manage.
type ReadWriteSink interface {
	Sink
	Source
}

// SkipUnits advances rc past n units (bytes or lines) and returns a
// reader positioned there. Past the end it returns an empty reader.
func SkipUnits(rc io.ReadCloser, unit Unit, n int64) (io.ReadCloser, error) {
	if n == 0 {
		return rc, nil
	}
	br := bufio.NewReader(rc)
	if unit == Bytes {
		if _, err := io.CopyN(io.Discard, br, n); err != nil && err != io.EOF {
			_ = rc.Close()
			return nil, err
		}
	} else {
		for i := int64(0); i < n; i++ {
			if _, err := br.ReadSlice('\n'); err != nil {
				if err == bufio.ErrBufferFull {
					i-- // a long line: keep reading the same one
					continue
				}
				if err == io.EOF {
					break
				}
				_ = rc.Close()
				return nil, err
			}
		}
	}
	return struct {
		io.Reader
		io.Closer
	}{br, rc}, nil
}
