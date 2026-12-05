package audio

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Memory is an in-memory Store for tests. A "presigned" part URL is
// mem://<uploadID>/<n>; tests send a part with PutPart instead of an HTTP PUT.
type Memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	uploads map[string]*memUpload
	next    int
}

type memUpload struct {
	key   string
	parts map[int32][]byte
}

func NewMemory() *Memory {
	return &Memory{objects: map[string][]byte{}, uploads: map[string]*memUpload{}}
}

// PutPart is what the client's PUT to S3 does; it returns the part's ETag.
func (m *Memory) PutPart(uploadID string, number int32, data []byte) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.uploads[uploadID]
	if u == nil {
		panic("memory store: no such upload " + uploadID)
	}
	u.parts[number] = append([]byte(nil), data...)
	return `"etag-` + strconv.Itoa(int(number)) + `"`
}

// Object returns the stored bytes; ok is false when there is none.
func (m *Memory) Object(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	return b, ok
}

// OpenUploads counts multipart uploads that are neither completed nor aborted.
func (m *Memory) OpenUploads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.uploads)
}

func (m *Memory) CreateUpload(_ context.Context, key, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	id := fmt.Sprintf("upload-%d", m.next)
	m.uploads[id] = &memUpload{key: key, parts: map[int32][]byte{}}
	return id, nil
}

func (m *Memory) PresignPart(_ context.Context, _, uploadID string, number int32, _ time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploads[uploadID] == nil {
		return "", ErrNoUpload
	}
	return fmt.Sprintf("mem://%s/%d", uploadID, number), nil
}

func (m *Memory) ListParts(_ context.Context, _, uploadID string) ([]Part, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.uploads[uploadID]
	if u == nil {
		return nil, ErrNoUpload
	}
	var parts []Part
	for n, b := range u.parts {
		parts = append(parts, Part{Number: n, ETag: `"etag-` + strconv.Itoa(int(n)) + `"`, Size: int64(len(b))})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	return parts, nil
}

func (m *Memory) CompleteUpload(_ context.Context, key, uploadID string, parts []Part) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.uploads[uploadID]
	if u == nil {
		return ErrNoUpload
	}
	sorted := append([]Part(nil), parts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Number < sorted[j].Number })
	var body []byte
	for _, p := range sorted {
		b, ok := u.parts[p.Number]
		if !ok {
			return fmt.Errorf("part %d was never uploaded", p.Number)
		}
		body = append(body, b...)
	}
	m.objects[key] = body
	delete(m.uploads, uploadID)
	return nil
}

func (m *Memory) AbortUpload(_ context.Context, _, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploads[uploadID] == nil {
		return ErrNoUpload
	}
	delete(m.uploads, uploadID)
	return nil
}

func (m *Memory) Size(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return 0, ErrNotFound
	}
	return int64(len(b)), nil
}

func (m *Memory) PresignGet(_ context.Context, key string, _ time.Duration, _, _ string) (string, error) {
	return "https://s3.test/" + key + "?signature=x", nil
}

func (m *Memory) Put(_ context.Context, key string, r io.Reader, limit int64, _ string) (int64, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return int64(len(b)), err
	}
	if int64(len(b)) > limit {
		return int64(len(b)), ErrTooLarge
	}
	m.mu.Lock()
	m.objects[key] = b
	m.mu.Unlock()
	return int64(len(b)), nil
}

func (m *Memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *Memory) Ping(context.Context) error { return nil }
