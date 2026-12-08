package recorder

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/konveyor/agentic-controller/recording"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"

	"github.com/konveyor/migration-harness/internal/acp"
	"github.com/konveyor/migration-harness/internal/redaction"
)

var testRun = recording.RunRef{Namespace: "ns", Name: "run", UID: "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}

// fakeConn stands in for the run connection.
type fakeConn struct {
	mu   sync.Mutex
	ch   chan acp.RawNotification
	base int64
	seq  int64
}

func (f *fakeConn) SubscribeRawNotificationsFrom(buffer int) (<-chan acp.RawNotification, int64, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ch = make(chan acp.RawNotification, buffer)
	once := sync.Once{}
	return f.ch, f.base, func() { once.Do(func() { close(f.ch) }) }
}

func (f *fakeConn) Seq() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq
}

// read advances the connection's sequence; deliver=false models a frame
// the fan-out dropped on its way to the recorder.
func (f *fakeConn) read(frame string, deliver bool) {
	f.mu.Lock()
	f.seq++
	n := acp.RawNotification{Seq: f.seq, Time: time.Now(), Method: "session/update", Frame: []byte(frame)}
	ch := f.ch
	f.mu.Unlock()
	if deliver {
		ch <- n
	}
}

func newRecorder(t *testing.T, store *recordings3.MemoryStore, red *redaction.Redactor) (*Recorder, *recordings3.Sink) {
	t.Helper()
	sink := recordings3.New(store, "pfx")
	r := Start(Config{
		Sink: sink, Run: testRun, TTL: time.Hour, Redactor: red,
		FlushInterval: 10 * time.Millisecond, CallTimeout: time.Second,
	})
	return r, sink
}

func transcriptLines(t *testing.T, sink *recordings3.Sink) []recording.Line {
	t.Helper()
	rc, err := sink.ReadStream(context.Background(), testRun, recording.StreamTranscript, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var out []recording.Line
	sc := bufio.NewScanner(rc)
	for sc.Scan() {
		var l recording.Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("transcript line is not JSON: %q", sc.Text())
		}
		out = append(out, l)
	}
	return out
}

func readStream(t *testing.T, sink *recordings3.Sink, stream string) string {
	t.Helper()
	rc, err := sink.ReadStream(context.Background(), testRun, stream, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func TestCleanRecordingIsCompleteAndRedacted(t *testing.T) {
	red := redaction.New("super-secret-token")
	r, sink := newRecorder(t, recordings3.NewMemoryStore(), red)
	conn := &fakeConn{base: 41, seq: 41}
	r.AttachRun(conn)

	conn.read(`{"jsonrpc":"2.0","method":"session/update","params":{"text":"hi super-secret-token"}}`, true)
	r.RecordFrame([]byte(`{"jsonrpc":"2.0","method":"session/prompt","id":1,"params":{}}`))
	conn.read(`{"jsonrpc":"2.0","method":"session/update","params":{"n":2}}`, true)

	stdout := r.LogWriter("harness")
	goose := r.LogWriter("goose")
	_, _ = stdout.Write([]byte("line one with super-secret-token\npartial "))
	_, _ = goose.Write([]byte("goose says hi\n"))
	_, _ = stdout.Write([]byte("rest\ntail-without-newline"))

	rep := r.Finalize(context.Background())
	if rep.State != recording.StateComplete || rep.GapCount != 0 || rep.LastFlush == nil {
		t.Fatalf("report = %+v; want complete", rep)
	}

	lines := transcriptLines(t, sink)
	if len(lines) != 3 {
		t.Fatalf("transcript has %d lines; want 3", len(lines))
	}
	for _, l := range lines {
		if l.T == nil || l.Frame == nil || l.Gap != nil {
			t.Fatalf("unexpected line %+v", l)
		}
		if strings.Contains(string(l.Frame), "super-secret-token") {
			t.Fatalf("secret recorded: %s", l.Frame)
		}
	}

	log := readStream(t, sink, recording.StreamAgentLog)
	if strings.Contains(log, "super-secret-token") {
		t.Fatalf("secret in log: %q", log)
	}
	for _, want := range []string{"line one with [redacted]\n", "partial rest\n", "goose says hi\n", "tail-without-newline"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log %q missing %q", log, want)
		}
	}

	meta, err := sink.Meta(context.Background(), testRun)
	if err != nil {
		t.Fatal(err)
	}
	if meta.State != recording.StateComplete || meta.EndedAt == nil || meta.TTLSeconds != 3600 {
		t.Fatalf("meta = %+v", meta)
	}
	if meta.Streams[recording.StreamTranscript] != 3 {
		t.Fatalf("meta stream lengths = %v", meta.Streams)
	}
}

func TestDroppedFramesBecomeGaps(t *testing.T) {
	r, sink := newRecorder(t, recordings3.NewMemoryStore(), nil)
	conn := &fakeConn{base: 0}
	r.AttachRun(conn)

	conn.read(`{"n":1}`, true)
	conn.read(`{"n":2}`, false) // dropped mid-stream
	conn.read(`{"n":3}`, true)
	conn.read(`{"n":4}`, false) // dropped final suffix

	// Let the consumer see frame 3 before finalizing.
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.mu.Lock()
		seen := r.lastSeq
		r.mu.Unlock()
		if seen == 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}

	rep := r.Finalize(context.Background())
	if rep.State != recording.StateIncomplete || rep.GapCount != 2 {
		t.Fatalf("report = %+v; want incomplete with two gaps", rep)
	}
	reasons := []string{rep.Gaps[0].Reason, rep.Gaps[1].Reason}
	if reasons[0] != recording.GapDropped || reasons[1] != recording.GapFinalSuffix {
		t.Fatalf("gap reasons = %v", reasons)
	}

	lines := transcriptLines(t, sink)
	// frame 1, gap, frame 3, final-suffix gap
	if len(lines) != 4 || lines[1].Gap == nil || lines[3].Gap == nil || string(lines[2].Frame) != `{"n":3}` {
		t.Fatalf("transcript = %+v", lines)
	}
}

func TestMetaIsDurableBeforeAnyChunk(t *testing.T) {
	store := recordings3.NewMemoryStore()
	var mu sync.Mutex
	down := true
	store.Fail = func(op, key string) error {
		mu.Lock()
		defer mu.Unlock()
		if down && op == "put" {
			return errors.New("sink unreachable")
		}
		return nil
	}
	r, sink := newRecorder(t, store, nil)
	r.RecordFrame([]byte(`{"early":true}`))
	time.Sleep(50 * time.Millisecond)
	if len(store.Keys()) != 0 {
		t.Fatalf("objects written while meta.json was not durable: %v", store.Keys())
	}
	mu.Lock()
	down = false
	mu.Unlock()

	rep := r.Finalize(context.Background())
	if rep.State != recording.StateComplete {
		t.Fatalf("report = %+v; a buffered frame should survive a transient outage", rep)
	}
	if lines := transcriptLines(t, sink); len(lines) != 1 {
		t.Fatalf("transcript = %+v", lines)
	}
}

func TestPersistentWriteFailureIsIncomplete(t *testing.T) {
	store := recordings3.NewMemoryStore()
	store.Fail = func(op, key string) error {
		if op == "put" && strings.Contains(key, recording.StreamAgentLog+".d/") {
			return errors.New("quota exceeded")
		}
		return nil
	}
	r, sink := newRecorder(t, store, nil)
	_, _ = r.LogWriter("h").Write([]byte("lost line\n"))
	rep := r.Finalize(context.Background())
	if rep.State != recording.StateIncomplete || rep.GapCount == 0 || rep.Gaps[0].Reason != recording.GapWriteFailed || rep.Gaps[0].Stream != recording.StreamAgentLog {
		t.Fatalf("report = %+v", rep)
	}
	meta, _ := sink.Meta(context.Background(), testRun)
	if meta.State != recording.StateIncomplete || meta.WriteFailures == 0 {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestOverflowIsAGapNotABlock(t *testing.T) {
	store := recordings3.NewMemoryStore()
	block := make(chan struct{})
	store.Fail = func(op, key string) error {
		if op == "put" && strings.Contains(key, ".d/") {
			<-block
		}
		return nil
	}
	sink := recordings3.New(store, "")
	r := Start(Config{Sink: sink, Run: testRun, MaxBufferBytes: 128, FlushInterval: time.Hour, CallTimeout: time.Second})
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			r.RecordFrame([]byte(`{"padding":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}`))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("intake blocked on a full buffer")
	}
	close(block)
	rep := r.Finalize(context.Background())
	if rep.State != recording.StateIncomplete {
		t.Fatalf("report = %+v", rep)
	}
	found := false
	for _, g := range rep.Gaps {
		if g.Reason == recording.GapQueueFull {
			found = true
		}
	}
	if !found {
		t.Fatalf("no queueFull gap in %+v", rep.Gaps)
	}
}

func TestRelayFile(t *testing.T) {
	r, sink := newRecorder(t, recordings3.NewMemoryStore(), redaction.New("loader-secret-x"))
	path := filepath.Join(t.TempDir(), "skill-loader.log")
	if err := os.WriteFile(path, []byte("loaded 3 skills\nwith loader-secret-x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.RelayFile(recording.StreamSkillLoaderLog, path); err != nil {
		t.Fatal(err)
	}
	if err := r.RelayFile(recording.StreamSkillLoaderLog, path+".missing"); err != nil {
		t.Fatalf("missing relay file: %v", err)
	}
	r.Finalize(context.Background())
	if got := readStream(t, sink, recording.StreamSkillLoaderLog); got != "loaded 3 skills\nwith [redacted]\n" {
		t.Fatalf("relayed log = %q", got)
	}
}
