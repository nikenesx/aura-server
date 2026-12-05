package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type Handler struct {
	// DBOK checks the database. Without it the API cannot do anything, so a
	// failing check makes /health answer 503. Nil means it is not checked.
	DBOK  func(context.Context) bool
	ASROK func(context.Context) bool
	// LLMOK is nil when no LLM is configured.
	LLMOK func(context.Context) bool
	// S3OK is nil when storage is not checked.
	S3OK func(context.Context) bool
}

type response struct {
	Status string `json:"status"`
	DB     string `json:"db"`
	ASR    string `json:"asr"`
	LLM    string `json:"llm"`
	S3     string `json:"s3"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	resp := response{
		Status: "ok",
		DB:     probe(r.Context(), h.DBOK, "unchecked"),
		ASR:    probe(r.Context(), h.ASROK, "unavailable"),
		LLM:    probe(r.Context(), h.LLMOK, "disabled"),
		S3:     probe(r.Context(), h.S3OK, "unavailable"),
	}
	code := http.StatusOK
	if resp.DB == "unavailable" {
		resp.Status = "unavailable"
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(resp)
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
