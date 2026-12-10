package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/nikenesx/aura-server/internal/jobs"
)

const healthyGrace = 30 * time.Minute

type Client struct {
	baseURL    string
	httpClient *http.Client

	mu     sync.Mutex
	lastOK time.Time
}

func NewClient(baseURL string, timeout time.Duration) *Client {
	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

func (c *Client) Healthy(ctx context.Context) bool {
	if c.probe(ctx) {
		c.mu.Lock()
		c.lastOK = time.Now()
		c.mu.Unlock()
		return true
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// One uvicorn worker cannot answer /health while it is transcribing.
	// A recent success means ASR is up and likely just busy.
	return !c.lastOK.IsZero() && time.Since(c.lastOK) < healthyGrace
}

// Reachable says whether the ASR service answers right now, without the grace
// Healthy allows: for alerts and the dashboard, which must notice a GPU server
// that went away. A busy service still answers /progress.
func (c *Client) Reachable(ctx context.Context) bool {
	if c.probe(ctx) {
		c.mu.Lock()
		c.lastOK = time.Now()
		c.mu.Unlock()
		return true
	}
	_, _, err := c.Progress(ctx)
	return err == nil
}

func (c *Client) probe(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return false
	}
	client := *c.httpClient
	client.Timeout = 3 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// Transcribe asks the ASR service to download the recording from audioURL and
// transcribe it. An unreachable or busy service returns jobs.ErrBusy, so the
// worker waits for it instead of failing the appointment while ASR restarts.
func (c *Client) Transcribe(ctx context.Context, filename, audioURL string) (jobs.Result, error) {
	payload, err := json.Marshal(map[string]string{"audio_url": audioURL, "filename": filename})
	if err != nil {
		return jobs.Result{}, fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/transcribe", bytes.NewReader(payload))
	if err != nil {
		return jobs.Result{}, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return jobs.Result{}, ctx.Err()
		}
		return jobs.Result{}, fmt.Errorf("%w: %w: call asr: %v", jobs.ErrBusy, jobs.ErrUnreachable, err)
	}
	defer resp.Body.Close()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return jobs.Result{}, fmt.Errorf("read asr response: %w", err)
	}
	// 503: the model is still loading or S3 hiccuped while ASR downloaded the file.
	if resp.StatusCode == http.StatusServiceUnavailable {
		return jobs.Result{}, fmt.Errorf("%w: %w: %s", jobs.ErrBusy, jobs.ErrUnreachable, asrDetail(answer))
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return jobs.Result{}, fmt.Errorf("%w: %s", jobs.ErrBusy, asrDetail(answer))
	}
	if resp.StatusCode != http.StatusOK {
		return jobs.Result{}, fmt.Errorf("asr status %d: %s", resp.StatusCode, asrDetail(answer))
	}

	var result jobs.Result
	if err := json.Unmarshal(answer, &result); err != nil {
		return jobs.Result{}, fmt.Errorf("decode asr response: %w", err)
	}
	if result.Phrases == nil {
		result.Phrases = []jobs.Phrase{}
	}
	return result, nil
}

// Progress is how far the ASR service has got with the recording in flight,
// 0..1. active is false when it is not transcribing anything.
func (c *Client) Progress(ctx context.Context) (fraction float64, active bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/progress", nil)
	if err != nil {
		return 0, false, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("asr progress status %d", resp.StatusCode)
	}
	var body struct {
		Active   bool    `json:"active"`
		Fraction float64 `json:"fraction"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&body); err != nil {
		return 0, false, err
	}
	return body.Fraction, body.Active, nil
}

func asrDetail(body []byte) string {
	var parsed struct {
		Detail any `json:"detail"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Detail != nil {
		return fmt.Sprint(parsed.Detail)
	}
	return string(body)
}
