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
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/konveyor/agentic-controller/recording"
)

// ObjectStore is the narrow object API the sink is written against. The
// production implementation is a minio-go client; tests use MemoryStore.
type ObjectStore interface {
	// Put stores r under key. size is the content length, or -1 when it
	// is not known in advance (compaction streams).
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get returns the object's content, or recording.ErrNotFound.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// List returns the keys under prefix. Non-recursive listing returns
	// the immediate children only, with "directories" (common prefixes)
	// ending in '/'.
	List(ctx context.Context, prefix string, recursive bool) ([]string, error)
	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
}

// minioStore adapts a minio-go client to ObjectStore.
type minioStore struct {
	client *minio.Client
	bucket string
}

// compactionPartSize bounds the memory a streamed (unknown-size) upload
// buffers per part. 5 MiB is S3's minimum multipart part size.
const compactionPartSize = 5 * 1024 * 1024

// maxRetries caps minio-go's own retry loop. The recorder retries a chunk
// on its own schedule and the harness exits on a budget; minio-go's
// default (10 attempts with backoff) would let one dead endpoint eat it.
const maxRetries = 2

// NewMinioStore builds the production store for cfg.
func NewMinioStore(cfg recording.S3Config) (ObjectStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:      credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure:     !cfg.Insecure,
		Region:     cfg.Region,
		MaxRetries: maxRetries,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
	})
	if err != nil {
		return nil, err
	}
	return &minioStore{client: client, bucket: cfg.Bucket}, nil
}

func (m *minioStore) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	opts := minio.PutObjectOptions{ContentType: contentType(key)}
	if size < 0 {
		opts.PartSize = compactionPartSize
	}
	_, err := m.client.PutObject(ctx, m.bucket, key, r, size, opts)
	return err
}

func (m *minioStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := m.client.GetObject(ctx, m.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, mapNotFound(err)
	}
	// GetObject is lazy; Stat surfaces a missing key now rather than on
	// the first Read.
	if _, err := obj.Stat(); err != nil {
		_ = obj.Close()
		return nil, mapNotFound(err)
	}
	return obj, nil
}

func (m *minioStore) List(ctx context.Context, prefix string, recursive bool) ([]string, error) {
	var keys []string
	for obj := range m.client.ListObjects(ctx, m.bucket, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: recursive,
	}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		keys = append(keys, obj.Key)
	}
	return keys, nil
}

func (m *minioStore) Delete(ctx context.Context, key string) error {
	err := m.client.RemoveObject(ctx, m.bucket, key, minio.RemoveObjectOptions{})
	if errors.Is(mapNotFound(err), recording.ErrNotFound) {
		return nil
	}
	return err
}

func mapNotFound(err error) error {
	if err == nil {
		return nil
	}
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchKey", "NoSuchObject":
		return recording.ErrNotFound
	}
	return err
}

func contentType(key string) string {
	switch {
	case strings.HasSuffix(key, ".json"):
		return "application/json"
	case strings.HasSuffix(key, ".jsonl"), strings.Contains(key, ".jsonl.d/"):
		return "application/x-ndjson"
	}
	return "text/plain; charset=utf-8"
}

// MemoryStore is an in-memory ObjectStore for tests. Fail, when set, is
// consulted before every operation and may inject an error.
type MemoryStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	Fail    func(op, key string) error
	// PutCount counts successful puts, for tests asserting idempotence.
	PutCount int
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{objects: map[string][]byte{}}
}

func (m *MemoryStore) fail(op, key string) error {
	if m.Fail != nil {
		return m.Fail(op, key)
	}
	return nil
}

// Put implements ObjectStore.
func (m *MemoryStore) Put(ctx context.Context, key string, r io.Reader, _ int64) error {
	if err := m.fail("put", key); err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = data
	m.PutCount++
	m.mu.Unlock()
	return nil
}

// Get implements ObjectStore.
func (m *MemoryStore) Get(_ context.Context, key string) (io.ReadCloser, error) {
	if err := m.fail("get", key); err != nil {
		return nil, err
	}
	m.mu.Lock()
	data, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return nil, recording.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// List implements ObjectStore.
func (m *MemoryStore) List(_ context.Context, prefix string, recursive bool) ([]string, error) {
	if err := m.fail("list", prefix); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for k := range m.objects {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		entry := k
		if !recursive {
			rest := k[len(prefix):]
			if i := strings.Index(rest, "/"); i >= 0 {
				entry = prefix + rest[:i+1]
			}
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Delete implements ObjectStore.
func (m *MemoryStore) Delete(_ context.Context, key string) error {
	if err := m.fail("delete", key); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

// Keys returns every stored key, sorted.
func (m *MemoryStore) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.objects))
	for k := range m.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Object returns a stored object's content.
func (m *MemoryStore) Object(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	return data, ok
}
