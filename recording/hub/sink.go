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

// Package hub implements the recording sink over Konveyor Hub buckets
// (ADR 0024 §5), the primary integration.
//
// Each recording is one Hub bucket, named by the run's directory in the
// artifact layout (agentruns/<namespace>/<name>-<uid>/). Its streams are
// files in the bucket, appended to with PATCH /buckets/{id}/{stream}, and
// meta.json is replaced with PUT. Nothing references the bucket, so it is
// an orphan to Hub: it is created with an expiration past the recording's
// own expiry, Hub's reaper keeps it until then, and the controller's
// reaper — the deletion authority — removes it first, when it is due.
//
// Bucket names are not unique, so the sink resolves a name by listing
// (GET /buckets?filter=name='<dir>') and takes the lowest ID. A bucket is
// created once; a duplicate can only come from a create whose response
// was lost, and it stays empty because every writer resolves the same way.
// Delete removes every bucket of the name.
//
// Hub replaces a file in place (truncate, then write), so a meta.json read
// can race a replacement and see a partial document: Meta retries that.
//
// Requires Hub with named, expiring buckets (tackle2-hub#1193) and bucket
// content append (tackle2-hub#1194).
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

// Client is a minimal Hub bucket API client.
type Client struct {
	// BaseURL is Hub's API root, e.g. http://tackle-hub.konveyor:8080.
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// Bucket is a Hub bucket's identity.
type Bucket struct {
	ID         uint       `json:"id,omitempty"`
	Name       string     `json:"name,omitempty"`
	Expiration *time.Time `json:"expiration,omitempty"`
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

// List returns the buckets whose name starts with prefix. The server-side
// filter narrows the listing; the prefix is re-checked here, since LIKE
// matching is looser than a prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]Bucket, error) {
	q := url.Values{"filter": {fmt.Sprintf("name~'%s*'", prefix)}}
	resp, err := c.do(ctx, http.MethodGet, "/buckets?"+q.Encode(), nil, "", "application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var all []Bucket
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, fmt.Errorf("decode hub bucket list: %w", err)
	}
	out := all[:0]
	for _, b := range all {
		if strings.HasPrefix(b.Name, prefix) {
			out = append(out, b)
		}
	}
	return out, nil
}

// Create creates a named bucket that Hub keeps, unreferenced, until
// expiration.
func (c *Client) Create(ctx context.Context, name string, expiration time.Time) (Bucket, error) {
	data, err := json.Marshal(Bucket{Name: name, Expiration: &expiration})
	if err != nil {
		return Bucket{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/buckets", bytes.NewReader(data), "application/json", "application/json")
	if err != nil {
		return Bucket{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var b Bucket
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		return Bucket{}, fmt.Errorf("decode hub bucket: %w", err)
	}
	return b, nil
}

func contentPath(id uint, file string) string {
	return "/buckets/" + strconv.FormatUint(uint64(id), 10) + "/" + url.PathEscape(file)
}

// Append appends data to a file in bucket id, creating it as needed.
func (c *Client) Append(ctx context.Context, id uint, file string, data []byte) error {
	return c.upload(ctx, http.MethodPatch, id, file, data)
}

// Put replaces a file in bucket id.
func (c *Client) Put(ctx context.Context, id uint, file string, data []byte) error {
	return c.upload(ctx, http.MethodPut, id, file, data)
}

func (c *Client) upload(ctx context.Context, method string, id uint, file string, data []byte) error {
	body, ct, err := multipartBody(file, data)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, method, contentPath(id, file), body, ct, "")
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Get streams a file in bucket id.
func (c *Client) Get(ctx context.Context, id uint, file string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodGet, contentPath(id, file), nil, "", "application/octet-stream")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Delete deletes bucket id and its content; a bucket already gone is not
// an error.
func (c *Client) Delete(ctx context.Context, id uint) error {
	resp, err := c.do(ctx, http.MethodDelete, "/buckets/"+strconv.FormatUint(uint64(id), 10), nil, "", "")
	if errors.Is(err, recording.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// RunHorizon bounds how long a run records. A recording's bucket expires
// in Hub no sooner than RunHorizon plus the recording's TTL after it is
// created, so Hub never reaps a recording before the controller would.
// A run's Hub token lives 24h, which already caps how long it can write.
const RunHorizon = 48 * time.Hour

// DefaultTTL is the TTL a bucket's expiration assumes when it is created
// before the recording's meta.json says otherwise.
const DefaultTTL = 30 * 24 * time.Hour

// Sink is the Hub recording sink.
type Sink struct {
	c   *Client
	now func() time.Time

	mu      sync.Mutex
	buckets map[recording.RunRef]uint
}

var _ recording.ReadWriteSink = (*Sink)(nil)

// New returns a sink over a Hub client.
func New(c *Client) *Sink {
	return &Sink{c: c, now: time.Now, buckets: map[recording.RunRef]uint{}}
}

// NewFromConfig returns a sink for a configured Hub.
func NewFromConfig(cfg recording.HubConfig) (*Sink, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return New(&Client{BaseURL: cfg.URL, Token: cfg.Token, HTTP: &http.Client{Timeout: 5 * time.Minute}}), nil
}

// bucketName is the Hub bucket name of a run's recording.
func bucketName(run recording.RunRef) string {
	return strings.TrimSuffix(run.Dir(), "/")
}

// runBuckets lists every bucket of a run's name, in ascending ID order.
func (s *Sink) runBuckets(ctx context.Context, run recording.RunRef) ([]uint, error) {
	name := bucketName(run)
	list, err := s.c.List(ctx, name)
	if err != nil {
		return nil, err
	}
	var ids []uint
	for _, b := range list {
		if b.Name == name {
			ids = append(ids, b.ID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// bucket resolves a run's bucket: the lowest ID of its name.
func (s *Sink) bucket(ctx context.Context, run recording.RunRef) (uint, bool, error) {
	s.mu.Lock()
	id, ok := s.buckets[run]
	s.mu.Unlock()
	if ok {
		return id, true, nil
	}
	ids, err := s.runBuckets(ctx, run)
	if err != nil || len(ids) == 0 {
		return 0, false, err
	}
	s.mu.Lock()
	s.buckets[run] = ids[0]
	s.mu.Unlock()
	return ids[0], true, nil
}

// ensureBucket resolves a run's bucket, creating it if it does not exist.
// It is resolved by listing rather than from the create response: a
// create whose response was lost may still have landed, and every writer
// must settle on the same bucket.
func (s *Sink) ensureBucket(ctx context.Context, run recording.RunRef, ttl time.Duration) (uint, error) {
	id, ok, err := s.bucket(ctx, run)
	if err != nil || ok {
		return id, err
	}
	_, cerr := s.c.Create(ctx, bucketName(run), s.now().Add(RunHorizon+ttl))
	if id, ok, err = s.bucket(ctx, run); err != nil {
		return 0, err
	}
	if !ok {
		if cerr == nil {
			cerr = fmt.Errorf("created bucket %s but cannot find it", bucketName(run))
		}
		return 0, cerr
	}
	return id, nil
}

func (s *Sink) forget(run recording.RunRef) {
	s.mu.Lock()
	delete(s.buckets, run)
	s.mu.Unlock()
}

// Open implements recording.Sink. It creates the run's bucket if it does
// not exist yet and learns the stream's current length. The stream's file
// is created by its first append.
func (s *Sink) Open(ctx context.Context, run recording.RunRef, stream string) (recording.StreamWriter, error) {
	if err := run.Validate(); err != nil {
		return nil, err
	}
	if !recording.ValidStream(stream) {
		return nil, fmt.Errorf("unknown stream %q", stream)
	}
	id, err := s.ensureBucket(ctx, run, DefaultTTL)
	if err != nil {
		return nil, err
	}
	w := &writer{sink: s, bucket: id, stream: stream, unit: recording.StreamUnit(stream)}
	if err := w.resync(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

type writer struct {
	sink   *Sink
	bucket uint
	stream string
	unit   recording.Unit

	mu     sync.Mutex
	length int64
	// dirty is set when an append failed: it may have landed anyway, so
	// the next append re-learns the durable length before writing.
	dirty bool
}

// resync learns the stream's durable length by reading it. Hub reports no
// size, and this happens only on open and after a failed append. A stream
// not yet written has no file, and length zero.
func (w *writer) resync(ctx context.Context) error {
	rc, err := w.sink.c.Get(ctx, w.bucket, w.stream)
	if errors.Is(err, recording.ErrNotFound) {
		w.length = 0
		return nil
	}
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
	if err := w.sink.c.Append(ctx, w.bucket, w.stream, data); err != nil {
		w.dirty = true
		return at, err
	}
	w.length = at + n
	return w.length, nil
}

func (w *writer) Close() error { return nil }

// WriteMeta implements recording.Sink. Hub replaces the file in place, so
// a concurrent reader may see it partly written; Meta retries that.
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
	ttl := max(time.Duration(meta.TTLSeconds)*time.Second, DefaultTTL)
	id, err := s.ensureBucket(ctx, run, ttl)
	if err != nil {
		return err
	}
	return s.c.Put(ctx, id, recording.MetaFile, data)
}

// metaAttempts bounds Meta's retries across a concurrent replacement.
const metaAttempts = 4

// metaRetryDelay spaces Meta's retries.
var metaRetryDelay = 100 * time.Millisecond

// Meta implements recording.Sink. A read that races a replacement sees a
// partial document; it is retried and never reported as ErrNotFound — the
// reaper deletes recordings it is told have no meta.json.
func (s *Sink) Meta(ctx context.Context, run recording.RunRef) (recording.Meta, error) {
	id, ok, err := s.bucket(ctx, run)
	if err != nil {
		return recording.Meta{}, err
	}
	if !ok {
		return recording.Meta{}, fmt.Errorf("%w: %s", recording.ErrNotFound, bucketName(run))
	}
	for attempt := 1; ; attempt++ {
		m, err := s.readMeta(ctx, id)
		var syntax *json.SyntaxError
		partial := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntax)
		if !partial {
			return m, err
		}
		if attempt == metaAttempts {
			return recording.Meta{}, fmt.Errorf("%s%s kept changing while being read: %w",
				run.Dir(), recording.MetaFile, err)
		}
		select {
		case <-ctx.Done():
			return recording.Meta{}, ctx.Err()
		case <-time.After(metaRetryDelay):
		}
	}
}

func (s *Sink) readMeta(ctx context.Context, id uint) (recording.Meta, error) {
	rc, err := s.c.Get(ctx, id, recording.MetaFile)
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

// Delete implements recording.Sink: every bucket of the run's name goes,
// meta.json with it.
func (s *Sink) Delete(ctx context.Context, run recording.RunRef) error {
	if err := run.Validate(); err != nil {
		return err
	}
	ids, err := s.runBuckets(ctx, run)
	if err != nil {
		return err
	}
	s.forget(run)
	var errs []error
	for _, id := range ids {
		if err := s.c.Delete(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// List implements recording.Sink.
func (s *Sink) List(ctx context.Context) ([]recording.RunRef, error) {
	list, err := s.c.List(ctx, recording.RootDir+"/")
	if err != nil {
		return nil, err
	}
	seen := map[recording.RunRef]bool{}
	var out []recording.RunRef
	for _, b := range list {
		ref, ok := recording.ParseDir(b.Name)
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
	id, ok, err := s.bucket(ctx, run)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", recording.ErrNotFound, bucketName(run))
	}
	rc, err := s.c.Get(ctx, id, stream)
	if err != nil {
		return nil, err
	}
	return recording.SkipUnits(rc, recording.StreamUnit(stream), max(offset, 0))
}
