// Command s3check walks the whole multipart flow against the configured
// bucket, so a provider's quirks show up before the server depends on them.
//
//	S3_ENDPOINT=... S3_BUCKET=... S3_ACCESS_KEY=... S3_SECRET_KEY=... go run ./cmd/s3check
//
// It writes only under the "s3check/" key prefix and cleans up after itself.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nikenesx/aura-server/internal/audio"
)

func main() {
	cfg := audio.S3Config{
		Endpoint:  strings.TrimRight(os.Getenv("S3_ENDPOINT"), "/"),
		Region:    envOr("S3_REGION", "ru-1"),
		Bucket:    os.Getenv("S3_BUCKET"),
		AccessKey: os.Getenv("S3_ACCESS_KEY"),
		SecretKey: os.Getenv("S3_SECRET_KEY"),
		Prefix:    "s3check/",
		PathStyle: os.Getenv("S3_PATH_STYLE") != "false",
	}
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		fmt.Println("set S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY and S3_SECRET_KEY")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := run(ctx, audio.NewS3(cfg)); err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, s audio.Store) error {
	failed := false
	step := func(name string, err error) bool {
		if err != nil {
			failed = true
			fmt.Printf("FAIL  %s: %v\n", name, err)
			return false
		}
		fmt.Printf("OK    %s\n", name)
		return true
	}
	stop := func() error {
		if failed {
			fmt.Println("\nS3 is not compatible yet: fix the first FAIL above.")
			return fmt.Errorf("failed")
		}
		return nil
	}

	if !step("head bucket", s.Ping(ctx)) {
		return stop()
	}

	key := fmt.Sprintf("probe-%d.m4a", time.Now().UnixNano())
	part1 := bytes.Repeat([]byte("a"), 5<<20) // every part but the last must be at least 5 MiB
	part2 := bytes.Repeat([]byte("b"), 1024)

	uploadID, err := s.CreateUpload(ctx, key, "audio/mp4")
	if !step("create multipart upload", err) {
		return stop()
	}
	aborted := false
	defer func() {
		if !aborted && failed {
			_ = s.AbortUpload(context.Background(), key, uploadID)
		}
	}()

	var parts []audio.Part
	for i, data := range [][]byte{part1, part2} {
		n := int32(i + 1)
		link, err := s.PresignPart(ctx, key, uploadID, n, time.Hour)
		if !step(fmt.Sprintf("presign part %d", n), err) {
			return stop()
		}
		etag, err := put(ctx, link, data)
		if !step(fmt.Sprintf("PUT part %d (%d bytes) to the presigned URL", n, len(data)), err) {
			return stop()
		}
		parts = append(parts, audio.Part{Number: n, ETag: etag})
	}

	listed, err := s.ListParts(ctx, key, uploadID)
	if step("list parts", err) {
		step("list parts reports both parts with sizes", check(len(listed) == 2 && listed[0].Size == int64(len(part1)) && listed[1].Size == int64(len(part2)), "got %+v", listed))
	}

	step("complete multipart upload", s.CompleteUpload(ctx, key, uploadID, parts))
	size, err := s.Size(ctx, key)
	if step("head object", err) {
		step("object size equals the sum of parts", check(size == int64(len(part1)+len(part2)), "got %d", size))
	}

	link, err := s.PresignGet(ctx, key, time.Hour, "Приём №1.m4a", "audio/mp4")
	if step("presign get", err) {
		resp, err := get(ctx, link, "")
		if step("GET the presigned URL", err) {
			step("response content type", check(resp.Header.Get("Content-Type") == "audio/mp4", "got %q", resp.Header.Get("Content-Type")))
			step("response content disposition", check(strings.Contains(resp.Header.Get("Content-Disposition"), "filename*=UTF-8''"), "got %q", resp.Header.Get("Content-Disposition")))
		}
		resp, err = get(ctx, link, "bytes=0-3")
		if step("Range request", err) {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			step("Range answered 206 with the right bytes", check(resp.StatusCode == http.StatusPartialContent && string(body) == "aaaa", "got %d %q", resp.StatusCode, body))
		}
	}
	step("delete object", s.Delete(ctx, key))
	_, err = s.Size(ctx, key)
	step("object is gone after delete", check(err != nil, "head still finds it"))

	abortKey := key + ".abort"
	abortID, err := s.CreateUpload(ctx, abortKey, "")
	if step("create second upload", err) {
		step("abort multipart upload", s.AbortUpload(ctx, abortKey, abortID))
		_, err = s.ListParts(ctx, abortKey, abortID)
		step("aborted upload is gone", check(err != nil, "list parts still works"))
	}
	aborted = true

	if err := stop(); err != nil {
		return err
	}
	fmt.Println("\nAll checks passed: this S3 works with aura-server.")
	return nil
}

func check(ok bool, format string, args ...any) error {
	if ok {
		return nil
	}
	return fmt.Errorf(format, args...)
}

func put(ctx context.Context, link string, data []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, link, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(data))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("no ETag header in the answer")
	}
	return etag, nil
}

func get(ctx context.Context, link, rng string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	return resp, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
