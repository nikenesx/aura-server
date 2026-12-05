// Package audio stores recordings in S3. The API never carries audio bytes
// for new uploads: the desktop app sends parts straight to the bucket through
// presigned URLs, and the ASR service downloads the file the same way.
package audio

import (
	"context"
	"errors"
	"io"
	"mime"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrNotFound = errors.New("audio not found")
	// ErrNoUpload means the multipart upload does not exist (completed, aborted or never created).
	ErrNoUpload = errors.New("upload not found")
	ErrTooLarge = errors.New("audio is too large")
)

// Part is one uploaded piece of a multipart upload.
type Part struct {
	Number int32
	ETag   string
	Size   int64
}

// Store is where recordings live. Keys are logical ("appointments/<id>/source.m4a");
// the implementation adds the bucket prefix.
type Store interface {
	CreateUpload(ctx context.Context, key, contentType string) (uploadID string, err error)
	// PresignPart returns a URL the client PUTs one part to.
	PresignPart(ctx context.Context, key, uploadID string, number int32, ttl time.Duration) (string, error)
	ListParts(ctx context.Context, key, uploadID string) ([]Part, error)
	CompleteUpload(ctx context.Context, key, uploadID string, parts []Part) error
	AbortUpload(ctx context.Context, key, uploadID string) error
	// Size is the object's size; ErrNotFound when there is no such object.
	Size(ctx context.Context, key string) (int64, error)
	// PresignGet returns a temporary download URL. filename and contentType
	// become the response headers, so the player sees the right type.
	PresignGet(ctx context.Context, key string, ttl time.Duration, filename, contentType string) (string, error)
	// Put streams r to the store, up to limit bytes (ErrTooLarge past that).
	// Only the legacy multipart upload uses it.
	Put(ctx context.Context, key string, r io.Reader, limit int64, contentType string) (int64, error)
	Delete(ctx context.Context, key string) error
	Ping(ctx context.Context) error
}

// Key is where an appointment's recording lives. ext includes the dot.
func Key(id, ext string) string {
	return "appointments/" + id + "/source" + ext
}

// ContentType guesses the audio type from a file name or key.
func ContentType(name string) string {
	switch ext := strings.ToLower(filepath.Ext(name)); ext {
	case ".m4a", ".mp4", ".aac":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".flac":
		return "audio/flac"
	default:
		return mime.TypeByExtension(ext)
	}
}
