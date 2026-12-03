// Package recorder persists a run's transcript and container log to a
// recording sink as the run executes (ADR 0024 §1).
//
// The recorder is a subscriber on the harness, never a participant: it
// takes the run connection's notifications at the raw level, the frames
// the harness itself authors (through the tee's frame hook), the request
// and response traffic notification fan-out cannot see (prompts, steer,
// cancel, asks and their outcomes, through the connection's frame
// observer), and a copy of the container log. Every intake path appends
// to an in-memory buffer under a mutex and returns: nothing on the run's
// path ever waits on the sink.
//
// The capture contract is loss-aware. Notifications carry the
// connection's sequence numbers, and a jump between consecutive ones is a
// frame the fan-out dropped; at Finalize the highest recorded sequence is
// reconciled against the connection's terminal one, which is the only way
// to see a dropped final suffix. A full buffer, a chunk the sink would not
// take, and either kind of drop all become gaps — in-stream for the
// transcript, in meta.json for every stream — and a recording with any
// gap or write failure is incomplete.
//
// Recording must never fail a run: an unreachable sink degrades the
// recording, not the run.
package recorder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/konveyor/agentic-controller/recording"

	"github.com/konveyor/migration-harness/internal/acp"
	"github.com/konveyor/migration-harness/internal/logging"
	"github.com/konveyor/migration-harness/internal/redaction"
)

// Defaults. Flush cadence is time-or-size, whichever comes first (ADR 0024
// open question 2): one second bounds live-follow latency and what a hard
// kill can lose; 256 KiB bounds a single chunk object.
const (
	DefaultFlushInterval  = time.Second
	DefaultChunkBytes     = 256 * 1024
	DefaultMaxBufferBytes = 8 * 1024 * 1024
	DefaultCallTimeout    = 10 * time.Second
	// DefaultMaxAttempts is how many consecutive flushes a chunk may fail
	// before it is given up as a write-failure gap, so a sink outage costs
	// a bounded window of the recording rather than growing memory.
	DefaultMaxAttempts = 3

	subscriberBuffer = 4096
	// maxPartialLine bounds a log line still waiting for its newline.
	maxPartialLine = 1024 * 1024
	// maxRelayBytes bounds a relayed file (the skill-loader log).
	maxRelayBytes = 16 * 1024 * 1024
)

// Config configures a recorder.
type Config struct {
	Sink     recording.Sink
	Run      recording.RunRef
	TTL      time.Duration
	Redactor *redaction.Redactor

	FlushInterval  time.Duration
	ChunkBytes     int
	MaxBufferBytes int
	CallTimeout    time.Duration
	MaxAttempts    int
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

func (c *Config) defaults() {
	if c.FlushInterval <= 0 {
		c.FlushInterval = DefaultFlushInterval
	}
	if c.ChunkBytes <= 0 {
		c.ChunkBytes = DefaultChunkBytes
	}
	if c.MaxBufferBytes <= 0 {
		c.MaxBufferBytes = DefaultMaxBufferBytes
	}
	if c.CallTimeout <= 0 {
		c.CallTimeout = DefaultCallTimeout
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// seqSource is the run connection, as the recorder needs it.
type seqSource interface {
	SubscribeRawNotificationsFrom(buffer int) (<-chan acp.RawNotification, int64, func())
	Seq() int64
}

type stream struct {
	name string
	unit recording.Unit
	w    recording.StreamWriter
	// buf holds bytes not yet durable: whole lines for the transcript,
	// whole (redacted) lines for logs.
	buf      []byte
	from, to time.Time
	failures int
	// dropping tracks an overflow in progress: from when, until when.
	dropping         bool
	dropFrom, dropTo time.Time
	// partials holds each log source's line still waiting for a newline.
	partials map[string][]byte
}

// Recorder records one run. Create it with Start.
type Recorder struct {
	cfg Config

	mu            sync.Mutex
	streams       map[string]*stream
	gaps          []recording.Gap
	writeFailures int
	startedAt     time.Time
	lastFlush     time.Time
	metaDurable   bool
	metaDirty     bool
	finalized     bool
	// sealed is set once Finalize has written the terminal meta.json;
	// no flush runs after it.
	sealed bool

	// Sequence tracking for the run connection, under mu.
	src          seqSource
	lastSeq      int64
	lastSeqTime  time.Time
	unsubscribe  func()
	consumerDone chan struct{}

	flushMu     sync.Mutex
	kick        chan struct{}
	stop        chan struct{}
	flusherDone chan struct{}
	finalOnce   sync.Once
	report      recording.Report
}

// Start creates a recorder and begins flushing. It tries to make meta.json
// durable immediately — before any chunk, so a prefix always carries its
// own TTL — but a sink that is down now is retried at every flush rather
// than failing anything.
func Start(cfg Config) *Recorder {
	cfg.defaults()
	now := cfg.Now()
	r := &Recorder{
		cfg:         cfg,
		streams:     map[string]*stream{},
		startedAt:   now,
		lastSeqTime: now,
		kick:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
		flusherDone: make(chan struct{}),
	}
	for _, name := range recording.Streams {
		r.streams[name] = &stream{name: name, unit: recording.StreamUnit(name), partials: map[string][]byte{}}
	}
	r.flush(context.Background())
	go r.run()
	return r
}

// Skipped is the report for a run the harness gated out: it never gets a
// recorder at all (ADR 0024 §3).
func Skipped(reason recording.SkipReason) recording.Report {
	return recording.Report{State: recording.StateSkipped, SkipReason: reason}
}

// AttachRun subscribes to the run connection's notifications. Call once,
// after the run session exists.
func (r *Recorder) AttachRun(src seqSource) {
	ch, base, cancel := src.SubscribeRawNotificationsFrom(subscriberBuffer)
	done := make(chan struct{})
	r.mu.Lock()
	r.src, r.lastSeq, r.unsubscribe, r.consumerDone = src, base, cancel, done
	r.lastSeqTime = r.cfg.Now()
	r.mu.Unlock()
	go func() {
		defer close(done)
		defer recoverWarn("recorder intake")
		for n := range ch {
			r.notification(n)
		}
	}()
}

func (r *Recorder) notification(n acp.RawNotification) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized {
		return
	}
	if n.Seq > r.lastSeq+1 {
		// Frames between the last one we received and this one were
		// dropped on the way to us: say so, in-stream, where they were.
		r.gapLocked(recording.Gap{From: r.lastSeqTime, To: n.Time, Reason: recording.GapDropped})
	}
	if n.Seq > r.lastSeq {
		r.lastSeq, r.lastSeqTime = n.Seq, n.Time
	}
	r.frameLocked(n.Time, n.Frame)
}

// RecordFrame records a frame that did not arrive as a run-connection
// notification: harness-authored run updates, and the prompts, steering,
// cancellation and asks the connection's observer sees. It copies frame.
func (r *Recorder) RecordFrame(frame []byte) {
	t := r.cfg.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized {
		return
	}
	r.frameLocked(t, frame)
}

// frameLocked redacts and appends one transcript line.
func (r *Recorder) frameLocked(t time.Time, frame []byte) {
	red := r.cfg.Redactor.Frame(frame)
	line, err := json.Marshal(recording.Line{T: &t, Frame: json.RawMessage(red)})
	if err != nil {
		// Not JSON at all: keep what was said, as a string.
		quoted, _ := json.Marshal(string(red))
		line, _ = json.Marshal(recording.Line{T: &t, Frame: quoted})
	}
	r.appendLocked(r.streams[recording.StreamTranscript], append(line, '\n'), t)
}

// gapLocked records a gap and, for the transcript, writes it in-stream.
func (r *Recorder) gapLocked(g recording.Gap) {
	r.gaps = append(r.gaps, g)
	r.metaDirty = true
	if g.Stream == "" {
		line, _ := json.Marshal(recording.Line{Gap: &g})
		r.appendLocked(r.streams[recording.StreamTranscript], append(line, '\n'), g.To)
	}
}

// appendLocked adds data to a stream's buffer, or drops it when the buffer
// is full — never blocking. An overflow becomes one gap, closed when data
// next fits.
func (r *Recorder) appendLocked(st *stream, data []byte, t time.Time) {
	if len(st.buf)+len(data) > r.cfg.MaxBufferBytes {
		if !st.dropping {
			st.dropping, st.dropFrom = true, t
		}
		st.dropTo = t
		return
	}
	if st.dropping {
		st.dropping = false
		g := recording.Gap{From: st.dropFrom, To: t, Reason: recording.GapQueueFull}
		if st.name != recording.StreamTranscript {
			g.Stream = st.name
		}
		r.gaps = append(r.gaps, g)
		r.metaDirty = true
		if g.Stream == "" {
			line, _ := json.Marshal(recording.Line{Gap: &g})
			st.buf = append(st.buf, append(line, '\n')...)
		}
	}
	if len(st.buf) == 0 {
		st.from = t
	}
	st.to = t
	st.buf = append(st.buf, data...)
	if len(st.buf) >= r.cfg.ChunkBytes {
		select {
		case r.kick <- struct{}{}:
		default:
		}
	}
}

// LogWriter returns a writer that records what is written to it as the
// container log, line by line and redacted. source distinguishes writers
// whose partial lines must not be spliced together. Writes never block
// and never fail.
func (r *Recorder) LogWriter(source string) io.Writer {
	return logWriter{r: r, source: source}
}

type logWriter struct {
	r      *Recorder
	source string
}

func (w logWriter) Write(p []byte) (int, error) {
	r := w.r
	t := r.cfg.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized {
		return len(p), nil
	}
	st := r.streams[recording.StreamAgentLog]
	pending := append(st.partials[w.source], p...)
	for {
		i := bytes.IndexByte(pending, '\n')
		if i < 0 {
			break
		}
		line := r.cfg.Redactor.Bytes(pending[:i])
		out := make([]byte, 0, len(line)+1)
		out = append(append(out, line...), '\n')
		r.appendLocked(st, out, t)
		pending = pending[i+1:]
	}
	if len(pending) > maxPartialLine {
		// A runaway line: record what there is rather than hold it all.
		r.appendLocked(st, append([]byte(nil), r.cfg.Redactor.Bytes(pending)...), t)
		pending = nil
	}
	st.partials[w.source] = append([]byte(nil), pending...)
	return len(p), nil
}

// RelayFile records a completed file as a log stream — the skill-loader's
// own log, which ran and exited before the harness started. A missing file
// is not an error: the loader wrote nothing, or was not told to.
func (r *Recorder) RelayFile(streamName, path string) error {
	if !recording.ValidStream(streamName) || recording.StreamUnit(streamName) != recording.Bytes {
		return errors.New("relay target must be a log stream")
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	// Bounded by the stream's buffer too: a larger append would be dropped
	// whole as a queueFull gap rather than recorded up to the bound.
	data, err := io.ReadAll(io.LimitReader(f, int64(min(maxRelayBytes, r.cfg.MaxBufferBytes))))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	t := r.cfg.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized {
		return nil
	}
	r.appendLocked(r.streams[streamName], r.cfg.Redactor.Bytes(data), t)
	r.kickLocked()
	return nil
}

func (r *Recorder) kickLocked() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (r *Recorder) run() {
	defer close(r.flusherDone)
	defer recoverWarn("recorder flusher")
	ticker := time.NewTicker(r.cfg.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
		case <-r.kick:
		}
		r.flush(context.Background())
	}
}

func (r *Recorder) call(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, r.cfg.CallTimeout)
}

func (r *Recorder) metaLocked(state recording.State) recording.Meta {
	m := recording.Meta{
		Run:           r.cfg.Run,
		State:         state,
		Gaps:          append([]recording.Gap(nil), r.gaps...),
		StartedAt:     r.startedAt,
		LastFlush:     r.lastFlush,
		TTLSeconds:    int64(r.cfg.TTL / time.Second),
		WriteFailures: r.writeFailures,
		Streams:       map[string]int64{},
	}
	if m.LastFlush.IsZero() {
		m.LastFlush = r.startedAt
	}
	for name, st := range r.streams {
		if st.w != nil && st.w.Length() > 0 {
			m.Streams[name] = st.w.Length()
		}
	}
	return m
}

// flush makes buffered data durable. Serialized: the flusher goroutine and
// Finalize never interleave.
func (r *Recorder) flush(parent context.Context) {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.mu.Lock()
	sealed := r.sealed
	r.mu.Unlock()
	if sealed {
		// Finalize has written the terminal meta.json; a late flusher pass
		// must not overwrite it with a recording-state one.
		return
	}
	r.flushLocked(parent)
}

// flushLocked is flush with flushMu already held.
func (r *Recorder) flushLocked(parent context.Context) {
	r.mu.Lock()
	durable := r.metaDurable
	initial := r.metaLocked(recording.StateRecording)
	r.mu.Unlock()
	if !durable {
		// meta.json first, always: a chunk never exists without the TTL
		// that lets a reaper remove it.
		ctx, cancel := r.call(parent)
		err := r.cfg.Sink.WriteMeta(ctx, r.cfg.Run, initial)
		cancel()
		if err != nil {
			logging.Warn("recording: meta.json not yet durable: %v", err)
			return
		}
		r.mu.Lock()
		r.metaDurable = true
		r.mu.Unlock()
	}

	wrote := false
	for _, name := range recording.Streams {
		if r.flushStream(parent, name) {
			wrote = true
		}
	}

	r.mu.Lock()
	if !wrote && !r.metaDirty {
		r.mu.Unlock()
		return
	}
	now := r.cfg.Now()
	m := r.metaLocked(recording.StateRecording)
	m.LastFlush = now
	r.mu.Unlock()
	ctx, cancel := r.call(parent)
	err := r.cfg.Sink.WriteMeta(ctx, r.cfg.Run, m)
	cancel()
	if err != nil {
		logging.Warn("recording: meta.json update: %v", err)
		return
	}
	r.mu.Lock()
	r.lastFlush = now
	r.metaDirty = false
	r.mu.Unlock()
}

// flushStream appends a stream's buffered bytes as one chunk. It reports
// whether anything became durable.
func (r *Recorder) flushStream(parent context.Context, name string) bool {
	r.mu.Lock()
	st := r.streams[name]
	n := len(st.buf)
	if n == 0 {
		r.mu.Unlock()
		return false
	}
	data := append([]byte(nil), st.buf[:n]...)
	from, to := st.from, st.to
	w := st.w
	r.mu.Unlock()

	var err error
	if w == nil {
		ctx, cancel := r.call(parent)
		w, err = r.cfg.Sink.Open(ctx, r.cfg.Run, name)
		cancel()
	}
	ok := false
	if err == nil {
		at := w.Length()
		want := at + units(st.unit, data)
		ctx, cancel := r.call(parent)
		var off int64
		off, err = w.Append(ctx, at, data)
		cancel()
		switch {
		case err != nil:
		case off != want:
			// The sink already held content at this offset that we did
			// not know about — a write whose response was lost, then
			// different data. Ours did not land; say so.
			err = errDiverged
		default:
			ok = true
		}
	}

	r.mu.Lock()
	if w != nil {
		st.w = w
	}
	if ok {
		st.buf = append([]byte(nil), st.buf[n:]...)
		st.failures = 0
		if len(st.buf) > 0 {
			st.from = to
		}
		r.mu.Unlock()
		return true
	}
	st.failures++
	attempt := st.failures
	if st.failures >= r.cfg.MaxAttempts || errors.Is(err, errDiverged) {
		r.dropChunkLocked(st, n, from, to)
	}
	r.mu.Unlock()
	// Logged outside the lock: the log is itself recorded, through mu.
	logging.Warn("recording: %s chunk not durable (attempt %d/%d): %v", name, attempt, r.cfg.MaxAttempts, err)
	return false
}

// errDiverged: the sink held content at our offset that we did not write.
var errDiverged = errors.New("stream offset diverged")

// dropChunkLocked gives up on the first n buffered bytes of a stream.
func (r *Recorder) dropChunkLocked(st *stream, n int, from, to time.Time) {
	st.buf = append([]byte(nil), st.buf[n:]...)
	st.failures = 0
	r.writeFailures++
	g := recording.Gap{From: from, To: to, Reason: recording.GapWriteFailed}
	if st.name != recording.StreamTranscript {
		g.Stream = st.name
	}
	r.gaps = append(r.gaps, g)
	r.metaDirty = true
	if g.Stream == "" {
		line, _ := json.Marshal(recording.Line{Gap: &g})
		st.buf = append(append(line, '\n'), st.buf...)
	}
	if len(st.buf) > 0 {
		st.from = to
	}
}

func units(u recording.Unit, data []byte) int64 {
	if u == recording.Lines {
		return int64(bytes.Count(data, []byte{'\n'}))
	}
	return int64(len(data))
}

// Finalize stops intake, makes everything it can durable, writes the
// terminal meta.json, and returns the report for the termination message.
// ctx bounds the whole of it: the harness is exiting. Safe to call more
// than once; later calls return the first report.
func (r *Recorder) Finalize(ctx context.Context) recording.Report {
	r.finalOnce.Do(func() { r.report = r.finalize(ctx) })
	return r.report
}

func (r *Recorder) finalize(ctx context.Context) recording.Report {
	// Stop taking notifications and let the consumer drain what the
	// subscription already holds.
	r.mu.Lock()
	unsub, done := r.unsubscribe, r.consumerDone
	r.mu.Unlock()
	if unsub != nil {
		unsub()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}

	// The connection's terminal sequence is read before taking mu: the
	// connection logs (and so reaches the recorder's log writer, which
	// takes mu) while holding its own lock, so holding mu across Seq
	// would invert the lock order and can deadlock the harness's exit.
	r.mu.Lock()
	src := r.src
	r.mu.Unlock()
	var terminal int64
	if src != nil {
		terminal = src.Seq()
	}

	r.mu.Lock()
	now := r.cfg.Now()
	if src != nil {
		if terminal > r.lastSeq {
			// The connection read frames after the last one we recorded:
			// a dropped final suffix, invisible to every other check.
			r.gapLocked(recording.Gap{From: r.lastSeqTime, To: now, Reason: recording.GapFinalSuffix})
		}
	}
	log := r.streams[recording.StreamAgentLog]
	for src, partial := range log.partials {
		if len(partial) > 0 {
			r.appendLocked(log, append([]byte(nil), r.cfg.Redactor.Bytes(partial)...), now)
		}
		delete(log.partials, src)
	}
	for _, st := range r.streams {
		if st.dropping {
			// An overflow still open at the end never closed itself.
			st.dropping = false
			g := recording.Gap{From: st.dropFrom, To: st.dropTo, Reason: recording.GapQueueFull}
			if st.name != recording.StreamTranscript {
				g.Stream = st.name
			}
			r.gaps = append(r.gaps, g)
		}
	}
	r.finalized = true
	r.mu.Unlock()

	close(r.stop)
	select {
	case <-r.flusherDone:
	case <-ctx.Done():
	}
	// The flusher may still be mid-pass if ctx expired first. Hold flushMu
	// across the final flushes and the drop below so no flusher pass can
	// interleave with them.
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	// Two attempts: one may have been cut short by the flusher's last
	// failure count.
	r.flushLocked(ctx)
	r.flushLocked(ctx)

	r.mu.Lock()
	for _, st := range r.streams {
		if len(st.buf) > 0 {
			r.dropChunkLocked(st, len(st.buf), st.from, st.to)
			st.buf = nil // the gap line written above cannot be made durable either
		}
	}
	if !r.metaDurable {
		// Nothing reached the sink at all.
		r.writeFailures++
	}
	state := recording.Verdict(r.gaps, r.writeFailures)
	end := r.cfg.Now()
	meta := r.metaLocked(state)
	meta.LastFlush, meta.EndedAt = end, &end
	r.mu.Unlock()

	err := r.cfg.Sink.Finalize(ctx, r.cfg.Run, meta)
	r.mu.Lock()
	r.sealed = true
	r.mu.Unlock()
	switch {
	case err == nil:
	case errors.Is(err, recording.ErrCompaction):
		// The terminal state is durable; only compaction fell short, and
		// the chunk sequence stays readable.
		logging.Warn("recording: %v", err)
	default:
		// The bucket still says "recording", which reads as incomplete by
		// inspection; report the same.
		logging.Warn("recording: terminal meta.json not durable: %v", err)
		state = recording.StateIncomplete
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil || errors.Is(err, recording.ErrCompaction) {
		r.lastFlush = end
	}
	rep := recording.Report{State: state, GapCount: len(r.gaps)}
	if !r.lastFlush.IsZero() {
		lf := r.lastFlush
		rep.LastFlush = &lf
	}
	if len(r.gaps) > 0 {
		n := min(len(r.gaps), recording.MaxReportedGaps)
		rep.Gaps = append([]recording.Gap(nil), r.gaps[:n]...)
	}
	return rep
}

func recoverWarn(what string) {
	if v := recover(); v != nil {
		logging.Warn("recording: %s panic: %v", what, v)
	}
}
