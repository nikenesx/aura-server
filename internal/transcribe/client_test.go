package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/jobs"
)

func TestHealthyRemembersRecentSuccess(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusOK)
			return
		}
		time.Sleep(4 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL, time.Minute)
	if !c.Healthy(context.Background()) {
		t.Fatal("first probe should succeed")
	}
	if !c.Healthy(context.Background()) {
		t.Fatal("busy ASR should still look healthy after a recent success")
	}
}

func TestTranscribeBusyIsErrBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":"asr is busy"}`))
	}))
	t.Cleanup(srv.Close)

	_, err := NewClient(srv.URL, time.Minute).Transcribe(context.Background(), "a.wav", "https://s3.test/a.wav?signature=x")
	if !errors.Is(err, jobs.ErrBusy) {
		t.Fatalf("want ErrBusy, got %v", err)
	}
}

func TestTranscribeSendsURLAsJSON(t *testing.T) {
	var got struct {
		AudioURL string `json:"audio_url"`
		Filename string `json:"filename"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("content type %q", ct)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"text":"hi","phrases":[],"duration":1}`))
	}))
	t.Cleanup(srv.Close)

	res, err := NewClient(srv.URL, time.Minute).Transcribe(context.Background(), "a.wav", "https://s3.test/a.wav?signature=x")
	if err != nil || res.Text != "hi" {
		t.Fatalf("transcribe: %v %+v", err, res)
	}
	if got.AudioURL != "https://s3.test/a.wav?signature=x" || got.Filename != "a.wav" {
		t.Fatalf("asr got %+v", got)
	}
}

func TestTranscribeServiceUnavailableIsErrBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"detail":"audio download failed"}`))
	}))
	t.Cleanup(srv.Close)

	_, err := NewClient(srv.URL, time.Minute).Transcribe(context.Background(), "a.wav", "https://s3.test/a.wav")
	if !errors.Is(err, jobs.ErrBusy) || !errors.Is(err, jobs.ErrUnreachable) {
		t.Fatalf("want ErrBusy and ErrUnreachable, got %v", err)
	}
}

func TestTranscribeUnreachableIsErrBusy(t *testing.T) {
	_, err := NewClient("http://127.0.0.1:1", time.Second).Transcribe(context.Background(), "a.wav", "https://s3.test/a.wav?signature=x")
	if !errors.Is(err, jobs.ErrBusy) || !errors.Is(err, jobs.ErrUnreachable) {
		t.Fatalf("want ErrBusy, got %v", err)
	}
}

func TestHealthyFalseWhenNeverReached(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", time.Second)
	if c.Healthy(context.Background()) {
		t.Fatal("expected unhealthy")
	}
}
