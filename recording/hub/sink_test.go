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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/konveyor/agentic-controller/recording"
)

// fakeHub mimics Hub's file API as tackle2-hub implements it: files are
// ID-addressed, created by name (POST /files/<name...>, multipart field
// "file"), appended with PATCH, and listed with a name filter — which the
// fake ignores, to exercise the client's own prefix check.
type fakeHub struct {
	mu    sync.Mutex
	next  uint
	files map[uint]*fakeFile
	// loseNextPatch makes the next PATCH land but answer 500.
	loseNextPatch bool
	// ghost, when set, is listed once more after it is deleted: a
	// listing that raced a meta.json replacement.
	ghost *File
	token string
}

type fakeFile struct {
	name string
	data []byte
}

func newFakeHub(t *testing.T) (*fakeHub, *Sink) {
	h := &fakeHub{files: map[uint]*fakeFile{}, token: "tok"}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return h, New(&Client{BaseURL: ts.URL, Token: "tok"})
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+h.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/files")
	rest = strings.TrimPrefix(rest, "/")
	upload := func() []byte {
		f, _, err := r.FormFile("file")
		if err != nil {
			return nil
		}
		b, _ := io.ReadAll(f)
		return b
	}
	switch {
	case r.Method == http.MethodGet && rest == "":
		var out []File
		for id, f := range h.files {
			out = append(out, File{ID: id, Name: f.name})
		}
		if h.ghost != nil {
			out = append(out, *h.ghost)
			h.ghost = nil
		}
		slices.SortFunc(out, func(a, b File) int { return int(a.ID) - int(b.ID) })
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost:
		h.next++
		h.files[h.next] = &fakeFile{name: rest, data: upload()}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(File{ID: h.next, Name: rest})
	default:
		id, err := strconv.ParseUint(rest, 10, 64)
		f := h.files[uint(id)]
		if err != nil || f == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write(f.data)
		case http.MethodPatch:
			f.data = append(f.data, upload()...)
			if h.loseNextPatch {
				h.loseNextPatch = false
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			delete(h.files, uint(id))
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

func (h *fakeHub) named(name string) []*fakeFile {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*fakeFile
	for _, f := range h.files {
		if f.name == name {
			out = append(out, f)
		}
	}
	return out
}

var run = recording.RunRef{Namespace: "tenant", Name: "run-a", UID: "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}

func read(t *testing.T, s *Sink, stream string, offset int64) string {
	t.Helper()
	rc, err := s.ReadStream(context.Background(), run, stream, offset)
	if err != nil {
		t.Fatalf("ReadStream(%s, %d): %v", stream, offset, err)
	}
	defer func() { _ = rc.Close() }()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func TestAppendReadAndIdempotentRetry(t *testing.T) {
	ctx := context.Background()
	h, s := newFakeHub(t)

	w, err := s.Open(ctx, run, recording.StreamTranscript)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := w.Append(ctx, 0, []byte("{\"a\":1}\n{\"a\":2}\n")); err != nil || n != 2 {
		t.Fatalf("append = %d, %v", n, err)
	}
	// The response to this append is lost, but the bytes landed.
	h.loseNextPatch = true
	if _, err := w.Append(ctx, 2, []byte("{\"a\":3}\n")); err == nil {
		t.Fatal("lost append reported success")
	}
	// The retry at the same offset resyncs and writes nothing twice.
	if n, err := w.Append(ctx, 2, []byte("{\"a\":3}\n")); err != nil || n != 3 {
		t.Fatalf("retry = %d, %v", n, err)
	}
	if _, err := w.Append(ctx, 9, []byte("x\n")); !errors.Is(err, recording.ErrOffsetAhead) {
		t.Fatalf("gap append err = %v", err)
	}
	if got := read(t, s, recording.StreamTranscript, 1); got != "{\"a\":2}\n{\"a\":3}\n" {
		t.Fatalf("transcript from 1 = %q", got)
	}

	// A reopened writer (a restarted harness, or salvage) learns the length.
	w2, err := s.Open(ctx, run, recording.StreamTranscript)
	if err != nil || w2.Length() != 3 {
		t.Fatalf("reopen length = %d, %v", w2.Length(), err)
	}
	if n := len(h.named(run.Dir() + recording.StreamTranscript)); n != 1 {
		t.Fatalf("%d transcript files; want 1", n)
	}

	lw, _ := s.Open(ctx, run, recording.StreamAgentLog)
	_, _ = lw.Append(ctx, 0, []byte("hello "))
	_, _ = lw.Append(ctx, 6, []byte("world\n"))
	if got := read(t, s, recording.StreamAgentLog, 6); got != "world\n" {
		t.Fatalf("agent.log from 6 = %q", got)
	}
}

func TestMetaReplaceFinalizeListDelete(t *testing.T) {
	ctx := context.Background()
	h, s := newFakeHub(t)
	if _, err := s.Meta(ctx, run); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("missing meta err = %v", err)
	}
	if err := s.WriteMeta(ctx, run, recording.Meta{State: recording.StateRecording, TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	w, _ := s.Open(ctx, run, recording.StreamAgentLog)
	_, _ = w.Append(ctx, 0, []byte("x\n"))
	end := time.Now().UTC().Truncate(time.Second)
	final := recording.Meta{State: recording.StateComplete, TTLSeconds: 60, EndedAt: &end}
	if err := s.Finalize(ctx, run, final); err != nil {
		t.Fatal(err)
	}
	m, err := s.Meta(ctx, run)
	if err != nil || m.State != recording.StateComplete || m.Run != run || m.SchemaVersion != recording.SchemaVersion {
		t.Fatalf("meta = %+v, %v", m, err)
	}
	if n := len(h.named(run.Dir() + recording.MetaFile)); n != 1 {
		t.Fatalf("%d meta files after replace; want 1", n)
	}

	// Another run, and a file that is not a recording, share the store.
	other := recording.RunRef{Namespace: "tenant", Name: "run-b", UID: "1b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}
	_ = s.WriteMeta(ctx, other, recording.Meta{State: recording.StateRecording})
	_, _ = s.c.Create(ctx, "report.html", []byte("<html/>"))

	refs, err := s.List(ctx)
	if err != nil || len(refs) != 2 {
		t.Fatalf("List = %v, %v", refs, err)
	}
	if err := s.Delete(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Meta(ctx, run); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("meta after delete err = %v", err)
	}
	if refs, _ := s.List(ctx); len(refs) != 1 || refs[0] != other {
		t.Fatalf("List after delete = %v", refs)
	}
	if len(h.named("report.html")) != 1 {
		t.Fatal("deleted a file that is not a recording")
	}
}

func TestReadMissingStreamIsNotFound(t *testing.T) {
	_, s := newFakeHub(t)
	_, err := s.ReadStream(context.Background(), run, recording.StreamTranscript, 0)
	if !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestBadTokenIsAnError(t *testing.T) {
	h, s := newFakeHub(t)
	h.token = "other"
	var se *StatusError
	if _, err := s.Meta(context.Background(), run); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("err = %v", err)
	}
}

// A listing that raced a meta.json replacement resolves a deleted file;
// Meta must retry rather than report the recording as having no meta.
func TestMetaRetriesAcrossReplacement(t *testing.T) {
	ctx := context.Background()
	h, s := newFakeHub(t)
	if err := s.WriteMeta(ctx, run, recording.Meta{State: recording.StateRecording}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.ghost = &File{ID: 999, Name: run.Dir() + recording.MetaFile}
	h.mu.Unlock()
	if m, err := s.Meta(ctx, run); err != nil || m.State != recording.StateRecording {
		t.Fatalf("meta = %+v, %v", m, err)
	}
}
