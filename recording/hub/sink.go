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

// Package hub implements the recording sink over Konveyor Hub's file API
// (ADR 0024 §5), the primary integration.
//
// Each stream is one Hub file, named by its place in the artifact layout
// (agentruns/<namespace>/<name>-<uid>/transcript.jsonl) and appended to
// with PATCH /files/{id} — the filesystem append the ADR expects of Hub.
// Hub reserves the agentruns/ names: its file reaper does not treat them
// as orphans, and the controller deletes them when they expire.
//
// Hub files are addressed by ID, not name, and a name is not unique, so
// the sink resolves names by listing (GET /files?filter=name~'<dir>*')
// and resolves duplicates deterministically:
//
//   - A stream is the lowest-ID file of its name. Streams are created
//     once; a duplicate can only come from a create whose response was
//     lost, and it stays empty because every writer resolves the same way.
//   - meta.json is the highest-ID file of its name. It is replaced by
//     creating a new file and then deleting the older ones, so a reader
//     always finds a whole meta.json — the newest that became durable.
//
// Requires Hub with POST /files/{name...} accepting slashes, the
// GET /files name filter, and the agentruns/ reaper exemption.
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/konveyor/agentic-controller/recording"
)

// Client is a minimal Hub file API client.
type Client struct {
	// BaseURL is Hub's API root, e.g. http://tackle-hub.konveyor:8080.
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// File is a Hub file's identity.
type File struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

// fileField is the multipart field Hub reads an upload from.
const fileField = "file"

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// StatusError is a non-success Hub response.
type StatusError struct {
	Method, Path string
	Code         int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("hub %s %s: %d %s", e.Method, e.Path, e.Code, strings.TrimSpace(e.Body))
}

func (c *Client) do(
	ctx context.Context, method, path string, body io.Reader, contentType, accept string,
) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: hub %s %s", recording.ErrNotFound, method, path)
		}
		return nil, &StatusError{Method: method, Path: path, Code: resp.StatusCode, Body: string(b)}
	}
	return resp, nil
}

func multipartBody(name string, data []byte) (io.Reader, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(fileField, name)
	if err != nil {
		return nil, "", err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return &buf, mw.FormDataContentType(), nil
}

// List returns the files whose name starts with prefix. The server-side
// filter narrows the listing; the prefix is re-checked here, since LIKE
// matching is looser than a prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]File, error) {
	q := url.Values{"filter": {fmt.Sprintf("name~'%s*'", prefix)}}
	resp, err := c.do(ctx, http.MethodGet, "/files?"+q.Encode(), nil, "", "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var all []File
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, fmt.Errorf("decode hub file list: %w", err)
	}
	out := all[:0]
	for _, f := range all {
		if strings.HasPrefix(f.Name, prefix) {
			out = append(out, f)
		}
	}
	return out, nil
}

// Create creates a file named name holding data.
func (c *Client) Create(ctx context.Context, name string, data []byte) (File, error) {
	body, ct, err := multipartBody(lastSegment(name), data)
	if err != nil {
		return File{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/files/"+escapePath(name), body, ct, "application/json")
	if err != nil {
		return File{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var f File
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return File{}, fmt.Errorf("decode hub file: %w", err)
	}
	return f, nil
}

// Append appends data to file id.
func (c *Client) Append(ctx context.Context, id uint, data []byte) error {
	body, ct, err := multipartBody("chunk", data)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPatch, "/files/"+strconv.FormatUint(uint64(id), 10), body, ct, "")
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Get streams file id's content.
func (c *Client) Get(ctx context.Context, id uint) (io.ReadCloser, error) {
	path := "/files/" + strconv.FormatUint(uint64(id), 10)
	resp, err := c.do(ctx, http.MethodGet, path, nil, "", "application/octet-stream")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Delete deletes file id; a file already gone is not an error.
func (c *Client) Delete(ctx context.Context, id uint) error {
	resp, err := c.do(ctx, http.MethodDelete, "/files/"+strconv.FormatUint(uint64(id), 10), nil, "", "")
	if errors.Is(err, recording.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func escapePath(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func lastSegment(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[i+1:]
	}
	return name
}

// Sink is the Hub recording sink.
type Sink struct {
	c *Client
}

var _ recording.ReadWriteSink = (*Sink)(nil)

// New returns a sink over a Hub client.
func New(c *Client) *Sink { return &Sink{c: c} }

// NewFromConfig returns a sink for a configured Hub.
func NewFromConfig(cfg recording.HubConfig) (*Sink, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return New(&Client{BaseURL: cfg.URL, Token: cfg.Token, HTTP: &http.Client{Timeout: 5 * time.Minute}}), nil
}

// runFiles lists a run's files, grouped by name in ascending ID order.
func (s *Sink) runFiles(ctx context.Context, run recording.RunRef) (map[string][]uint, error) {
	files, err := s.c.List(ctx, run.Dir())
	if err != nil {
		return nil, err
	}
	out := map[string][]uint{}
	for _, f := range files {
		name := strings.TrimPrefix(f.Name, run.Dir())
		out[name] = append(out[name], f.ID)
	}
	for k := range out {
		slices.Sort(out[k])
	}
	return out, nil
}

// streamFile resolves a stream to its file: the lowest ID of its name.
func (s *Sink) streamFile(ctx context.Context, run recording.RunRef, stream string) (uint, bool, error) {
	files, err := s.runFiles(ctx, run)
	if err != nil {
		return 0, false, err
	}
	ids := files[stream]
	if len(ids) == 0 {
		return 0, false, nil
	}
	return ids[0], true, nil
}

// Open implements recording.Sink. It creates the stream's file if it does
// not exist yet and learns its current length.
func (s *Sink) Open(ctx context.Context, run recording.RunRef, stream string) (recording.StreamWriter, error) {
	if err := run.Validate(); err != nil {
		return nil, err
	}
	if !recording.ValidStream(stream) {
		return nil, fmt.Errorf("unknown stream %q", stream)
	}
	id, ok, err := s.streamFile(ctx, run, stream)
	if err != nil {
		return nil, err
	}
	if !ok {
		// Created, then resolved by listing rather than from the
		// response: a create whose response was lost may still have
		// landed, and every writer must settle on the same file.
		_, cerr := s.c.Create(ctx, run.Dir()+stream, nil)
		if id, ok, err = s.streamFile(ctx, run, stream); err != nil {
			return nil, err
		}
		if !ok {
			if cerr == nil {
				cerr = fmt.Errorf("created %s but cannot find it", stream)
			}
			return nil, cerr
		}
	}
	w := &writer{sink: s, id: id, unit: recording.StreamUnit(stream)}
	if err := w.resync(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

type writer struct {
	sink *Sink
	id   uint
	unit recording.Unit

	mu     sync.Mutex
	length int64
	// dirty is set when an append failed: it may have landed anyway, so
	// the next append re-learns the durable length before writing.
	dirty bool
}

// resync learns the file's durable length by reading it. Hub reports no
// size, and this happens only on open and after a failed append.
func (w *writer) resync(ctx context.Context) error {
	rc, err := w.sink.c.Get(ctx, w.id)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	n, err := countUnits(rc, w.unit)
	if err != nil {
		return err
	}
	w.length = n
	return nil
}

func countUnits(r io.Reader, unit recording.Unit) (int64, error) {
	if unit == recording.Bytes {
		return io.Copy(io.Discard, r)
	}
	var n int64
	buf := make([]byte, 64*1024)
	for {
		k, err := r.Read(buf)
		n += int64(bytes.Count(buf[:k], []byte{'\n'}))
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

func (w *writer) Length() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.length
}

// Append implements recording.StreamWriter: idempotent on at, as Hub
// compares the file's size (ADR 0024 §5).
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
	if err := w.sink.c.Append(ctx, w.id, data); err != nil {
		w.dirty = true
		return at, err
	}
	w.length = at + n
	return w.length, nil
}

func (w *writer) Close() error { return nil }

// WriteMeta implements recording.Sink: a new meta.json is created, then
// the older ones are deleted. Readers take the newest, so the replacement
// is atomic for them.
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
	if _, err := s.c.Create(ctx, run.Dir()+recording.MetaFile, data); err != nil {
		return err
	}
	files, err := s.runFiles(ctx, run)
	if err != nil {
		return nil // the new meta.json is durable; stale ones go next time
	}
	ids := files[recording.MetaFile]
	for _, id := range ids[:max(len(ids)-1, 0)] {
		_ = s.c.Delete(ctx, id)
	}
	return nil
}

// metaAttempts bounds Meta's retries across a concurrent replacement.
const metaAttempts = 4

// Meta implements recording.Sink. A meta.json can be replaced between the
// listing and the read; the file it resolved is then gone, but the
// recording is not. That 404 is retried against a fresh listing and is
// never reported as ErrNotFound — the reaper deletes recordings it is told
// have no meta.json.
func (s *Sink) Meta(ctx context.Context, run recording.RunRef) (recording.Meta, error) {
	for attempt := 1; ; attempt++ {
		files, err := s.runFiles(ctx, run)
		if err != nil {
			return recording.Meta{}, err
		}
		ids := files[recording.MetaFile]
		if len(ids) == 0 {
			return recording.Meta{}, fmt.Errorf("%w: %s%s", recording.ErrNotFound, run.Dir(), recording.MetaFile)
		}
		m, err := s.readMeta(ctx, ids[len(ids)-1])
		if errors.Is(err, recording.ErrNotFound) {
			if attempt < metaAttempts {
				continue
			}
			return recording.Meta{}, fmt.Errorf("%s%s kept changing while being read", run.Dir(), recording.MetaFile)
		}
		return m, err
	}
}

func (s *Sink) readMeta(ctx context.Context, id uint) (recording.Meta, error) {
	rc, err := s.c.Get(ctx, id)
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

// Finalize implements recording.Sink. Hub streams are single appended
// files, so there is nothing to compact: the terminal meta.json is all.
func (s *Sink) Finalize(ctx context.Context, run recording.RunRef, meta recording.Meta) error {
	return s.WriteMeta(ctx, run, meta)
}

// Delete implements recording.Sink: every file but meta.json first,
// meta.json last, so a partial delete stays discoverable and is retried
// by the next reaper pass.
func (s *Sink) Delete(ctx context.Context, run recording.RunRef) error {
	if err := run.Validate(); err != nil {
		return err
	}
	files, err := s.runFiles(ctx, run)
	if err != nil {
		return err
	}
	var errs []error
	for name, ids := range files {
		if name == recording.MetaFile {
			continue
		}
		for _, id := range ids {
			if err := s.c.Delete(ctx, id); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	for _, id := range files[recording.MetaFile] {
		if err := s.c.Delete(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// List implements recording.Sink.
func (s *Sink) List(ctx context.Context) ([]recording.RunRef, error) {
	files, err := s.c.List(ctx, recording.RootDir+"/")
	if err != nil {
		return nil, err
	}
	seen := map[recording.RunRef]bool{}
	var out []recording.RunRef
	for _, f := range files {
		i := strings.LastIndex(f.Name, "/")
		if i < 0 {
			continue
		}
		ref, ok := recording.ParseDir(f.Name[:i+1])
		if !ok || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out, nil
}

// ReadStream implements recording.Source.
func (s *Sink) ReadStream(
	ctx context.Context, run recording.RunRef, stream string, offset int64,
) (io.ReadCloser, error) {
	if !recording.ValidStream(stream) {
		return nil, fmt.Errorf("unknown stream %q", stream)
	}
	id, ok, err := s.streamFile(ctx, run, stream)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s%s", recording.ErrNotFound, run.Dir(), stream)
	}
	rc, err := s.c.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return recording.SkipUnits(rc, recording.StreamUnit(stream), max(offset, 0))
}
