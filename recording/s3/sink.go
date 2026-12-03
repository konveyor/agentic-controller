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

// Package s3 is the S3-compatible recording sink (ADR 0024 §5).
//
// S3 has no append, so each flush is materialised as its own object under
// the stream's chunk directory, named by the offsets it covers:
//
//	<prefix>agentruns/<ns>/<name>-<uid>/transcript.jsonl.d/0000000000000000-0000000000000042
//
// The key is a pure function of the chunk's start offset and length, so a
// retried PUT of a chunk whose first response was lost overwrites itself
// rather than duplicating, and the stream's durable length is the highest
// end offset in a listing — no object has to be read to resume. Readers
// concatenate chunks in key order. Finalize compacts the sequence into
// the single logical object (transcript.jsonl, agent.log, ...) and only
// then records it in meta.json and removes the chunks, so a failed
// compaction leaves the sequence readable as the source of truth (ADR 0024
// open question 3: best-effort compaction, sequence retained).
package s3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/konveyor/agentic-controller/recording"
)

// ErrCompaction wraps a Finalize error that left the recording's terminal
// meta.json durable but did not compact every stream. The chunk sequence
// remains readable.
var ErrCompaction = errors.New("compaction incomplete")

// Sink is the S3 implementation of recording.Sink and recording.Source.
type Sink struct {
	store  ObjectStore
	prefix string
}

var _ recording.ReadWriteSink = (*Sink)(nil)

// New returns a sink over store, rooted at prefix (normalised).
func New(store ObjectStore, prefix string) *Sink {
	return &Sink{store: store, prefix: recording.NormalizePrefix(prefix)}
}

// NewFromConfig returns a sink for an S3-compatible endpoint.
func NewFromConfig(cfg recording.S3Config) (*Sink, error) {
	store, err := NewMinioStore(cfg)
	if err != nil {
		return nil, err
	}
	return New(store, cfg.Prefix), nil
}

// Root is the key prefix of a run's recording.
func (s *Sink) Root(run recording.RunRef) string { return s.prefix + run.Dir() }

func (s *Sink) chunkDir(run recording.RunRef, stream string) string {
	return s.Root(run) + stream + ".d/"
}

func chunkName(start, end int64) string { return fmt.Sprintf("%016d-%016d", start, end) }

type chunk struct {
	key        string
	start, end int64
}

func parseChunk(dir, key string) (chunk, bool) {
	name := strings.TrimPrefix(key, dir)
	a, b, ok := strings.Cut(name, "-")
	if !ok || strings.Contains(name, "/") {
		return chunk{}, false
	}
	start, err1 := strconv.ParseInt(a, 10, 64)
	end, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end <= start {
		return chunk{}, false
	}
	return chunk{key: key, start: start, end: end}, true
}

// chunks lists a stream's chunk sequence in offset order, dropping any
// chunk that overlaps one before it (defensive: the writer never produces
// one).
func (s *Sink) chunks(ctx context.Context, run recording.RunRef, stream string) ([]chunk, error) {
	dir := s.chunkDir(run, stream)
	keys, err := s.store.List(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	var out []chunk
	for _, k := range keys {
		if c, ok := parseChunk(dir, k); ok {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].start < out[j].start })
	var clean []chunk
	var covered int64
	for _, c := range out {
		if c.start < covered {
			continue
		}
		clean = append(clean, c)
		covered = c.end
	}
	return clean, nil
}

// Open implements recording.Sink.
func (s *Sink) Open(ctx context.Context, run recording.RunRef, stream string) (recording.StreamWriter, error) {
	if err := run.Validate(); err != nil {
		return nil, err
	}
	if !recording.ValidStream(stream) {
		return nil, fmt.Errorf("unknown stream %q", stream)
	}
	w := &writer{sink: s, run: run, stream: stream, unit: recording.StreamUnit(stream)}
	if err := w.resync(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

type writer struct {
	sink   *Sink
	run    recording.RunRef
	stream string
	unit   recording.Unit

	mu     sync.Mutex
	length int64
	// dirty is set when a put failed: it may have landed anyway, so the
	// next append re-learns the durable length before writing.
	dirty bool
}

func (w *writer) resync(ctx context.Context) error {
	cs, err := w.sink.chunks(ctx, w.run, w.stream)
	if err != nil {
		return err
	}
	if len(cs) > 0 {
		w.length = cs[len(cs)-1].end
	}
	return nil
}

func (w *writer) Length() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.length
}

func (w *writer) Append(ctx context.Context, at int64, data []byte) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dirty {
		if err := w.resync(ctx); err != nil {
			return w.length, err
		}
		w.dirty = false
	}
	switch {
	case at < w.length:
		return w.length, nil // a retry of an already-durable chunk
	case at > w.length:
		return w.length, recording.ErrOffsetAhead
	case len(data) == 0:
		return at, nil
	}
	n := int64(len(data))
	if w.unit == recording.Lines {
		if data[len(data)-1] != '\n' {
			return at, fmt.Errorf("transcript chunk does not end on a line boundary")
		}
		n = int64(bytes.Count(data, []byte{'\n'}))
	}
	end := at + n
	key := w.sink.chunkDir(w.run, w.stream) + chunkName(at, end)
	if err := w.sink.store.Put(ctx, key, bytes.NewReader(data), int64(len(data))); err != nil {
		w.dirty = true
		return at, err
	}
	w.length = end
	return end, nil
}

func (w *writer) Close() error { return nil }

// WriteMeta implements recording.Sink. A single PUT is atomic on S3.
func (s *Sink) WriteMeta(ctx context.Context, run recording.RunRef, meta recording.Meta) error {
	if err := run.Validate(); err != nil {
		return err
	}
	meta.SchemaVersion = recording.SchemaVersion
	meta.Run = run
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.store.Put(ctx, s.Root(run)+recording.MetaFile, bytes.NewReader(data), int64(len(data)))
}

// Meta implements recording.Sink.
func (s *Sink) Meta(ctx context.Context, run recording.RunRef) (recording.Meta, error) {
	rc, err := s.store.Get(ctx, s.Root(run)+recording.MetaFile)
	if err != nil {
		return recording.Meta{}, err
	}
	defer func() { _ = rc.Close() }()
	var m recording.Meta
	if err := json.NewDecoder(rc).Decode(&m); err != nil {
		return recording.Meta{}, fmt.Errorf("decode %s: %w", recording.MetaFile, err)
	}
	return m, nil
}

// Finalize implements recording.Sink: the terminal meta.json is made
// durable first — the recording's state must never wait on compaction —
// then each stream is compacted best-effort.
func (s *Sink) Finalize(ctx context.Context, run recording.RunRef, meta recording.Meta) error {
	if err := s.WriteMeta(ctx, run, meta); err != nil {
		return err
	}
	var errs []error
	for _, stream := range recording.Streams {
		if meta.IsCompacted(stream) {
			continue
		}
		ok, err := s.compact(ctx, run, stream)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", stream, err))
			continue
		}
		if !ok {
			continue
		}
		meta.Compacted = append(meta.Compacted, stream)
		if err := s.WriteMeta(ctx, run, meta); err != nil {
			// The compacted object exists but is not yet authoritative;
			// readers keep using the chunks, which are still there.
			errs = append(errs, fmt.Errorf("%s: record compaction: %w", stream, err))
			meta.Compacted = meta.Compacted[:len(meta.Compacted)-1]
			continue
		}
		if err := s.deleteChunks(ctx, run, stream); err != nil {
			errs = append(errs, fmt.Errorf("%s: remove chunks: %w", stream, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrCompaction, errors.Join(errs...))
	}
	return nil
}

// compact concatenates a stream's chunks into its logical object. It
// reports false when the stream has no chunks.
func (s *Sink) compact(ctx context.Context, run recording.RunRef, stream string) (bool, error) {
	cs, err := s.chunks(ctx, run, stream)
	if err != nil || len(cs) == 0 {
		return false, err
	}
	r := &chunkReader{ctx: ctx, store: s.store, chunks: cs}
	defer func() { _ = r.Close() }()
	if err := s.store.Put(ctx, s.Root(run)+stream, r, -1); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Sink) deleteChunks(ctx context.Context, run recording.RunRef, stream string) error {
	keys, err := s.store.List(ctx, s.chunkDir(run, stream), true)
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range keys {
		if err := s.store.Delete(ctx, k); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Delete implements recording.Sink: every object but meta.json first,
// meta.json last, so a partial delete stays discoverable and is retried
// by the next reaper pass.
func (s *Sink) Delete(ctx context.Context, run recording.RunRef) error {
	if err := run.Validate(); err != nil {
		return err
	}
	root := s.Root(run)
	keys, err := s.store.List(ctx, root, true)
	if err != nil {
		return err
	}
	metaKey := root + recording.MetaFile
	var errs []error
	for _, k := range keys {
		if k == metaKey {
			continue
		}
		if err := s.store.Delete(ctx, k); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return s.store.Delete(ctx, metaKey)
}

// List implements recording.Sink. It walks the two directory levels under
// agentruns/ with delimiter listings rather than enumerating every chunk
// object in the bucket.
func (s *Sink) List(ctx context.Context) ([]recording.RunRef, error) {
	base := s.prefix + recording.RootDir + "/"
	namespaces, err := s.store.List(ctx, base, false)
	if err != nil {
		return nil, err
	}
	var out []recording.RunRef
	for _, ns := range namespaces {
		if !strings.HasSuffix(ns, "/") {
			continue
		}
		runs, err := s.store.List(ctx, ns, false)
		if err != nil {
			return nil, err
		}
		for _, dir := range runs {
			if !strings.HasSuffix(dir, "/") {
				continue
			}
			if ref, ok := recording.ParseDir(strings.TrimPrefix(dir, s.prefix)); ok {
				out = append(out, ref)
			}
		}
	}
	return out, nil
}

// ReadStream implements recording.Source.
func (s *Sink) ReadStream(ctx context.Context, run recording.RunRef, stream string, offset int64) (io.ReadCloser, error) {
	if !recording.ValidStream(stream) {
		return nil, fmt.Errorf("unknown stream %q", stream)
	}
	if offset < 0 {
		offset = 0
	}
	meta, err := s.Meta(ctx, run)
	if err != nil {
		return nil, err
	}
	unit := recording.StreamUnit(stream)
	if meta.IsCompacted(stream) {
		rc, err := s.store.Get(ctx, s.Root(run)+stream)
		if err != nil {
			return nil, err
		}
		return skip(rc, unit, offset)
	}
	cs, err := s.chunks(ctx, run, stream)
	if err != nil {
		return nil, err
	}
	var from []chunk
	var lead int64
	for _, c := range cs {
		if c.end <= offset {
			continue
		}
		if len(from) == 0 && c.start < offset {
			lead = offset - c.start
		}
		from = append(from, c)
	}
	r := &chunkReader{ctx: ctx, store: s.store, chunks: from}
	if lead == 0 {
		return r, nil
	}
	return skip(r, unit, lead)
}

// skip advances rc past n units and returns a reader positioned there.
func skip(rc io.ReadCloser, unit recording.Unit, n int64) (io.ReadCloser, error) {
	if n == 0 {
		return rc, nil
	}
	br := bufio.NewReader(rc)
	if unit == recording.Bytes {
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

// chunkReader concatenates chunks, opening each lazily.
type chunkReader struct {
	ctx    context.Context
	store  ObjectStore
	chunks []chunk
	cur    io.ReadCloser
}

func (r *chunkReader) Read(p []byte) (int, error) {
	for {
		if r.cur == nil {
			if len(r.chunks) == 0 {
				return 0, io.EOF
			}
			rc, err := r.store.Get(r.ctx, r.chunks[0].key)
			if err != nil {
				return 0, err
			}
			r.cur = rc
			r.chunks = r.chunks[1:]
		}
		n, err := r.cur.Read(p)
		if err == io.EOF {
			_ = r.cur.Close()
			r.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (r *chunkReader) Close() error {
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}
