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

package s3

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/konveyor/agentic-controller/recording"
)

var run = recording.RunRef{Namespace: "ns", Name: "my-run", UID: "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}

func readAll(t *testing.T, s *Sink, stream string, offset int64) string {
	t.Helper()
	rc, err := s.ReadStream(context.Background(), run, stream, offset)
	if err != nil {
		t.Fatalf("ReadStream(%s, %d): %v", stream, offset, err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newSink(t *testing.T) (*Sink, *MemoryStore) {
	t.Helper()
	store := NewMemoryStore()
	s := New(store, "/recordings/")
	meta := recording.Meta{State: recording.StateRecording, TTLSeconds: 60}
	if err := s.WriteMeta(context.Background(), run, meta); err != nil {
		t.Fatal(err)
	}
	return s, store
}

func TestAppendIsIdempotentAndResumable(t *testing.T) {
	ctx := context.Background()
	s, store := newSink(t)

	w, err := s.Open(ctx, run, recording.StreamTranscript)
	if err != nil {
		t.Fatal(err)
	}
	off, err := w.Append(ctx, 0, []byte("{\"a\":1}\n{\"a\":2}\n"))
	if err != nil || off != 2 {
		t.Fatalf("first append = %d, %v; want 2", off, err)
	}
	puts := store.PutCount
	// A retry of the same chunk (its response was lost) writes nothing.
	off, err = w.Append(ctx, 0, []byte("{\"a\":1}\n{\"a\":2}\n"))
	if err != nil || off != 2 || store.PutCount != puts {
		t.Fatalf("retry = %d, %v (puts %d→%d); want 2 and no write", off, err, puts, store.PutCount)
	}
	// An offset past the durable end is refused, never leaves a hole.
	if _, err := w.Append(ctx, 5, []byte("x\n")); !errors.Is(err, recording.ErrOffsetAhead) {
		t.Fatalf("ahead append err = %v; want ErrOffsetAhead", err)
	}
	// A partial line cannot be a transcript chunk.
	if _, err := w.Append(ctx, 2, []byte("{\"a\":3}")); err == nil {
		t.Fatal("unterminated transcript chunk accepted")
	}

	// Reopening learns the durable length from the listing.
	w2, err := s.Open(ctx, run, recording.StreamTranscript)
	if err != nil {
		t.Fatal(err)
	}
	if w2.Length() != 2 {
		t.Fatalf("resumed length = %d; want 2", w2.Length())
	}
	if _, err := w2.Append(ctx, 2, []byte("{\"a\":3}\n")); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s, recording.StreamTranscript, 0); got != "{\"a\":1}\n{\"a\":2}\n{\"a\":3}\n" {
		t.Fatalf("transcript = %q", got)
	}
	if got := readAll(t, s, recording.StreamTranscript, 1); got != "{\"a\":2}\n{\"a\":3}\n" {
		t.Fatalf("transcript from line 1 = %q", got)
	}
	if got := readAll(t, s, recording.StreamTranscript, 3); got != "" {
		t.Fatalf("transcript from end = %q", got)
	}
}

func TestFailedPutThatLandedIsNotDuplicated(t *testing.T) {
	ctx := context.Background()
	s, store := newSink(t)
	w, _ := s.Open(ctx, run, recording.StreamAgentLog)

	// The PUT lands but its response is lost: the store has the object,
	// the writer sees an error.
	store.Fail = func(op, key string) error {
		if op == "put" && strings.Contains(key, ".d/") {
			store.Fail = nil
			_ = store.Put(ctx, key, strings.NewReader("hello "), 6)
			return errors.New("connection reset")
		}
		return nil
	}
	if _, err := w.Append(ctx, 0, []byte("hello ")); err == nil {
		t.Fatal("expected the injected error")
	}
	// The caller retries the same chunk: the writer resyncs and treats it
	// as already durable.
	off, err := w.Append(ctx, 0, []byte("hello "))
	if err != nil || off != 6 {
		t.Fatalf("retry = %d, %v; want 6", off, err)
	}
	if _, err := w.Append(ctx, 6, []byte("world\n")); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s, recording.StreamAgentLog, 0); got != "hello world\n" {
		t.Fatalf("log = %q", got)
	}
	if got := readAll(t, s, recording.StreamAgentLog, 8); got != "rld\n" {
		t.Fatalf("log from byte 8 = %q", got)
	}
}

func TestFinalizeCompactsAndKeepsOffsets(t *testing.T) {
	ctx := context.Background()
	s, store := newSink(t)
	w, _ := s.Open(ctx, run, recording.StreamTranscript)
	for i, line := range []string{"a\n", "b\nc\n", "d\n"} {
		if _, err := w.Append(ctx, w.Length(), []byte(line)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	now := time.Now().UTC()
	meta := recording.Meta{State: recording.StateComplete, LastFlush: now, EndedAt: &now, TTLSeconds: 60}
	if err := s.Finalize(ctx, run, meta); err != nil {
		t.Fatal(err)
	}
	for _, k := range store.Keys() {
		if strings.Contains(k, ".d/") {
			t.Fatalf("chunk %s survived compaction", k)
		}
	}
	got, err := s.Meta(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != recording.StateComplete || !got.IsCompacted(recording.StreamTranscript) {
		t.Fatalf("meta = %+v", got)
	}
	if r := readAll(t, s, recording.StreamTranscript, 2); r != "c\nd\n" {
		t.Fatalf("compacted read from line 2 = %q", r)
	}
}

func TestFailedCompactionLeavesSequenceReadable(t *testing.T) {
	ctx := context.Background()
	s, store := newSink(t)
	w, _ := s.Open(ctx, run, recording.StreamAgentLog)
	_, _ = w.Append(ctx, 0, []byte("one\n"))
	_, _ = w.Append(ctx, 4, []byte("two\n"))

	store.Fail = func(op, key string) error {
		if op == "put" && strings.HasSuffix(key, "/"+recording.StreamAgentLog) {
			return errors.New("bucket full")
		}
		return nil
	}
	now := time.Now()
	err := s.Finalize(ctx, run, recording.Meta{State: recording.StateComplete, LastFlush: now, TTLSeconds: 60})
	if !errors.Is(err, ErrCompaction) {
		t.Fatalf("Finalize err = %v; want ErrCompaction", err)
	}
	m, _ := s.Meta(ctx, run)
	if m.State != recording.StateComplete || m.IsCompacted(recording.StreamAgentLog) {
		t.Fatalf("meta = %+v; want terminal and not compacted", m)
	}
	if got := readAll(t, s, recording.StreamAgentLog, 0); got != "one\ntwo\n" {
		t.Fatalf("log = %q", got)
	}
}

func TestListAndDelete(t *testing.T) {
	ctx := context.Background()
	s, store := newSink(t)
	other := recording.RunRef{Namespace: "other", Name: "x-y-z", UID: "11111111-2222-3333-4444-555555555555"}
	if err := s.WriteMeta(ctx, other, recording.Meta{State: recording.StateRecording}); err != nil {
		t.Fatal(err)
	}
	w, _ := s.Open(ctx, run, recording.StreamAgentLog)
	_, _ = w.Append(ctx, 0, []byte("log\n"))

	refs, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("List = %v; want two runs", refs)
	}
	found := false
	for _, r := range refs {
		if r == other {
			found = true
		}
	}
	if !found {
		t.Fatalf("List = %v; missing %v", refs, other)
	}

	// A failing chunk delete must keep meta.json, so the prefix is found
	// and retried next pass.
	store.Fail = func(op, key string) error {
		if op == "delete" && strings.Contains(key, ".d/") {
			return errors.New("denied")
		}
		return nil
	}
	if err := s.Delete(ctx, run); err == nil {
		t.Fatal("expected partial delete error")
	}
	if _, err := s.Meta(ctx, run); err != nil {
		t.Fatalf("meta gone after a partial delete: %v", err)
	}
	store.Fail = nil
	if err := s.Delete(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Meta(ctx, run); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("Meta after delete err = %v", err)
	}
	for _, k := range store.Keys() {
		if strings.HasPrefix(k, s.Root(run)) {
			t.Fatalf("key %s survived delete", k)
		}
	}
}
