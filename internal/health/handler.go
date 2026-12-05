package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type Handler struct {
	ASROK func(context.Context) bool
	// LLMOK is nil when no LLM is configured.
	LLMOK func(context.Context) bool
	// S3OK is nil when storage is not checked.
	S3OK func(context.Context) bool
}

type response struct {
	Status string `json:"status"`
	ASR    string `json:"asr"`
	LLM    string `json:"llm"`
	S3     string `json:"s3"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response{
		Status: "ok",
		ASR:    probe(r.Context(), h.ASROK, "unavailable"),
		LLM:    probe(r.Context(), h.LLMOK, "disabled"),
		S3:     probe(r.Context(), h.S3OK, "unavailable"),
	})
}

func probe(ctx context.Context, ok func(context.Context) bool, missing string) string {
	switch {
	case ok == nil:
		return missing
	case ok(ctx):
		return "ok"
	default:
		return "unavailable"
	}
}

// Cached turns a check into a probe that runs at most once per ttl (and gives
// up after 3 seconds), so a busy /health endpoint does not hammer the backend.
func Cached(ttl time.Duration, check func(context.Context) error) func(context.Context) bool {
	var (
		mu     sync.Mutex
		last   time.Time
		lastOK bool
	)
	return func(ctx context.Context) bool {
		mu.Lock()
		defer mu.Unlock()
		if !last.IsZero() && time.Since(last) < ttl {
			return lastOK
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		lastOK = check(ctx) == nil
		last = time.Now()
		return lastOK
	}
}
