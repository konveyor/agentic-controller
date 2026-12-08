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
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/konveyor/agentic-controller/recording"
)

// fakeHub mimics Hub's bucket API as tackle2-hub implements it (with
// tackle2-hub#1193 and #1194): buckets are ID-addressed, created with a
// name and an expiration, listed with a name filter — which the fake
// ignores, to exercise the client's own check — and hold files that PUT
// replaces and PATCH appends to (multipart field "file").
type fakeHub struct {
	mu      sync.Mutex
	next    uint
	buckets map[uint]*fakeBucket
	// loseNextPatch makes the next PATCH land but answer 500.
	loseNextPatch bool
	// tornMetaReads makes the next n meta.json reads return a partial
	// document: a read that raced Hub's in-place replacement.
	tornMetaReads int
	// duplicateCreate makes the next bucket create also land a second,
	// higher-ID bucket of the same name, as a retried create would.
	duplicateCreate bool
	token           string
}

type fakeBucket struct {
	name       string
	expiration *time.Time
	files      map[string][]byte
}

func newFakeHub(t *testing.T) (*fakeHub, *Sink) {
	h := &fakeHub{buckets: map[uint]*fakeBucket{}, token: "tok"}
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
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/buckets")
	rest = strings.TrimPrefix(rest, "/")
	if rest == "" {
		switch r.Method {
		case http.MethodGet:
			out := []Bucket{}
			for id, b := range h.buckets {
				out = append(out, Bucket{ID: id, Name: b.name, Expiration: b.expiration})
			}
			slices.SortFunc(out, func(a, b Bucket) int { return int(a.ID) - int(b.ID) })
			_ = json.NewEncoder(w).Encode(out)
		case http.MethodPost:
			var in Bucket
			_ = json.NewDecoder(r.Body).Decode(&in)
			n := 1
			if h.duplicateCreate {
				h.duplicateCreate = false
				n = 2
			}
			for range n {
				h.next++
				h.buckets[h.next] = &fakeBucket{name: in.Name, expiration: in.Expiration, files: map[string][]byte{}}
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(Bucket{ID: h.next - uint(n) + 1, Name: in.Name, Expiration: in.Expiration})
		}
		return
	}
	idPart, file, _ := strings.Cut(rest, "/")
	file, _ = url.PathUnescape(file)
	id, err := strconv.ParseUint(idPart, 10, 64)
	b := h.buckets[uint(id)]
	if err != nil || b == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	upload := func() []byte {
		f, _, err := r.FormFile("file")
		if err != nil {
			return nil
		}
		data, _ := io.ReadAll(f)
		return data
	}
	switch {
	case file == "" && r.Method == http.MethodDelete:
		delete(h.buckets, uint(id))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet:
		data, ok := b.files[file]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if file == recording.MetaFile && h.tornMetaReads > 0 {
			h.tornMetaReads--
			data = data[:len(data)/2]
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodPut:
		b.files[file] = upload()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPatch:
		b.files[file] = append(b.files[file], upload()...)
		if h.loseNextPatch {
			h.loseNextPatch = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *fakeHub) named(name string) []*fakeBucket {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*fakeBucket
	for _, b := range h.buckets {
		if b.name == name {
			out = append(out, b)
		}
	}
	return out
}

const tenant = "tenant"

var run = recording.RunRef{Namespace: tenant, Name: "run-a", UID: "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}

const runBucket = "agentruns/tenant/run-a-0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"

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

	// A reopened writer (a restarted harness, or salvage) learns the
	// length, from a sink that has not cached the bucket.
	w2, err := New(s.c).Open(ctx, run, recording.StreamTranscript)
	if err != nil || w2.Length() != 3 {
		t.Fatalf("reopen length = %d, %v", w2.Length(), err)
	}
	if n := len(h.named(runBucket)); n != 1 {
		t.Fatalf("%d buckets; want 1", n)
	}

	lw, _ := s.Open(ctx, run, recording.StreamAgentLog)
	if lw.Length() != 0 {
		t.Fatalf("unwritten stream length = %d", lw.Length())
	}
	_, _ = lw.Append(ctx, 0, []byte("hello "))
	_, _ = lw.Append(ctx, 6, []byte("world\n"))
	if got := read(t, s, recording.StreamAgentLog, 6); got != "world\n" {
		t.Fatalf("agent.log from 6 = %q", got)
	}
}

// Hub reaps an unreferenced bucket created without an expiration within
// minutes: every recording bucket must carry one past its own expiry.
func TestBucketCreatedWithExpiration(t *testing.T) {
	ctx := context.Background()
	h, s := newFakeHub(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ttl := int64((60 * 24 * time.Hour).Seconds())
	if err := s.WriteMeta(ctx, run, recording.Meta{State: recording.StateRecording, TTLSeconds: ttl}); err != nil {
		t.Fatal(err)
	}
	b := h.named(runBucket)
	if len(b) != 1 || b[0].expiration == nil {
		t.Fatalf("bucket = %+v", b)
	}
	if want := now.Add(RunHorizon + 60*24*time.Hour); !b[0].expiration.Equal(want) {
		t.Fatalf("expiration = %v; want %v", b[0].expiration, want)
	}

	// A bucket created by Open, before any meta.json, assumes DefaultTTL.
	other := recording.RunRef{Namespace: tenant, Name: "run-b", UID: run.UID}
	if _, err := s.Open(ctx, other, recording.StreamAgentLog); err != nil {
		t.Fatal(err)
	}
	b = h.named(strings.TrimSuffix(other.Dir(), "/"))
	if len(b) != 1 || b[0].expiration == nil || !b[0].expiration.Equal(now.Add(RunHorizon+DefaultTTL)) {
		t.Fatalf("bucket = %+v", b)
	}
}

// A create that landed twice leaves two buckets of the run's name; every
// writer settles on the lower ID, and Delete removes both.
func TestDuplicateBucketResolvesToLowestID(t *testing.T) {
	ctx := context.Background()
	h, s := newFakeHub(t)
	h.duplicateCreate = true
	w, err := s.Open(ctx, run, recording.StreamAgentLog)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Append(ctx, 0, []byte("x\n"))
	if got := read(t, New(s.c), recording.StreamAgentLog, 0); got != "x\n" {
		t.Fatalf("agent.log = %q", got)
	}
	if n := len(h.named(runBucket)); n != 2 {
		t.Fatalf("%d buckets; want 2", n)
	}
	if err := s.Delete(ctx, run); err != nil {
		t.Fatal(err)
	}
	if n := len(h.named(runBucket)); n != 0 {
		t.Fatalf("%d buckets after delete; want 0", n)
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
	m, err := New(s.c).Meta(ctx, run)
	if err != nil || m.State != recording.StateComplete || m.Run != run || m.SchemaVersion != recording.SchemaVersion {
		t.Fatalf("meta = %+v, %v", m, err)
	}

	// Another run, and a bucket that is not a recording, share the store.
	other := recording.RunRef{Namespace: tenant, Name: "run-b", UID: "1b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}
	_ = s.WriteMeta(ctx, other, recording.Meta{State: recording.StateRecording})
	_, _ = s.c.Create(ctx, "analysis", time.Now().Add(time.Hour))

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
	if len(h.named("analysis")) != 1 {
		t.Fatal("deleted a bucket that is not a recording")
	}
}

// A bucket written before its meta.json (Open precedes WriteMeta) has no
// meta: that is ErrNotFound, which the reaper acts on only once the run
// is gone.
func TestBucketWithoutMetaIsNotFound(t *testing.T) {
	ctx := context.Background()
	_, s := newFakeHub(t)
	if _, err := s.Open(ctx, run, recording.StreamAgentLog); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Meta(ctx, run); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestReadMissingStreamIsNotFound(t *testing.T) {
	ctx := context.Background()
	_, s := newFakeHub(t)
	if _, err := s.ReadStream(ctx, run, recording.StreamTranscript, 0); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("no bucket: err = %v", err)
	}
	_ = s.WriteMeta(ctx, run, recording.Meta{State: recording.StateRecording})
	if _, err := s.ReadStream(ctx, run, recording.StreamTranscript, 0); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("no stream: err = %v", err)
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

// Hub replaces meta.json in place, so a read can see it partly written.
// Meta must retry rather than fail or report the recording as having no
// meta.
func TestMetaRetriesTornRead(t *testing.T) {
	ctx := context.Background()
	h, s := newFakeHub(t)
	metaRetryDelay = time.Millisecond
	if err := s.WriteMeta(ctx, run, recording.Meta{State: recording.StateRecording}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.tornMetaReads = 2
	h.mu.Unlock()
	if m, err := s.Meta(ctx, run); err != nil || m.State != recording.StateRecording {
		t.Fatalf("meta = %+v, %v", m, err)
	}
	h.mu.Lock()
	h.tornMetaReads = metaAttempts
	h.mu.Unlock()
	if _, err := s.Meta(ctx, run); err == nil || errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("persistently torn meta err = %v", err)
	}
}
