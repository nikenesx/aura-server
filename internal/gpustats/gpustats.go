// Package gpustats samples how loaded the GPU server is: the model server's
// own counters (requests in flight and waiting, KV cache, tokens per second)
// and the card's readings (utilisation, memory, power). It keeps the last day
// in memory for the admin dashboard; a restart starts the chart afresh.
package gpustats

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sample is one reading. Pointers are nil when that source did not answer.
type Sample struct {
	At time.Time `json:"at"`

	Running    *float64 `json:"running"`    // requests the model is working on
	Waiting    *float64 `json:"waiting"`    // requests queued in the model server
	KVCache    *float64 `json:"kv_cache"`   // 0..1 of the KV cache in use
	PromptTPS  *float64 `json:"prompt_tps"` // prompt tokens read per second since the last sample
	GenTPS     *float64 `json:"gen_tps"`    // tokens written per second since the last sample
	GPUUtil    *float64 `json:"gpu_util"`   // 0..100
	MemUsedMiB *float64 `json:"mem_used_mib"`
	MemTotMiB  *float64 `json:"mem_total_mib"`
	PowerW     *float64 `json:"power_w"`
	PowerMaxW  *float64 `json:"power_limit_w"`
	TempC      *float64 `json:"temp_c"`
}

type Sampler struct {
	llmURL   string // the model server, /metrics is read
	statsURL string // the GPU readings service; empty leaves them out
	every    time.Duration
	keep     time.Duration
	client   *http.Client

	mu      sync.Mutex
	samples []Sample
	last    counters
}

type counters struct {
	at          time.Time
	prompt, gen float64
	ok          bool
}

// New samples every 15 seconds and keeps a day.
func New(llmURL, statsURL string) *Sampler {
	return &Sampler{
		llmURL: strings.TrimRight(llmURL, "/"), statsURL: statsURL,
		every: 15 * time.Second, keep: 24 * time.Hour,
		client: &http.Client{Timeout: 4 * time.Second},
	}
}

// Run samples until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		s.sample(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Samples returns the kept readings, oldest first.
func (s *Sampler) Samples() []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Sample(nil), s.samples...)
}

func (s *Sampler) sample(ctx context.Context) {
	now := time.Now().UTC()
	smp := Sample{At: now}
	if m, err := s.vllm(ctx); err == nil {
		smp.Running, smp.Waiting = ptr(m["vllm:num_requests_running"]), ptr(m["vllm:num_requests_waiting"])
		if v, ok := m["vllm:kv_cache_usage_perc"]; ok {
			smp.KVCache = ptr(v)
		} else if v, ok := m["vllm:gpu_cache_usage_perc"]; ok {
			smp.KVCache = ptr(v)
		}
		prompt, gen := m["vllm:prompt_tokens_total"], m["vllm:generation_tokens_total"]
		s.mu.Lock()
		if s.last.ok && prompt >= s.last.prompt && gen >= s.last.gen {
			dt := now.Sub(s.last.at).Seconds()
			smp.PromptTPS, smp.GenTPS = ptr((prompt-s.last.prompt)/dt), ptr((gen-s.last.gen)/dt)
		}
		s.last = counters{at: now, prompt: prompt, gen: gen, ok: true}
		s.mu.Unlock()
	} else {
		slog.Debug("gpu stats: model server metrics", "error", err)
		s.mu.Lock()
		s.last.ok = false
		s.mu.Unlock()
	}
	if s.statsURL != "" {
		if g, err := s.gpu(ctx); err == nil {
			smp.GPUUtil, smp.MemUsedMiB, smp.MemTotMiB = g.Util, g.MemUsed, g.MemTotal
			smp.PowerW, smp.PowerMaxW, smp.TempC = g.Power, g.PowerLimit, g.Temp
		} else {
			slog.Debug("gpu stats: readings", "error", err)
		}
	}
	s.mu.Lock()
	s.samples = append(s.samples, smp)
	cut := 0
	for cut < len(s.samples) && now.Sub(s.samples[cut].At) > s.keep {
		cut++
	}
	s.samples = s.samples[cut:]
	s.mu.Unlock()
}

func ptr(v float64) *float64 { return &v }

// vllm reads the Prometheus text the model server serves, summing a metric's
// series (labels differ per engine).
func (s *Sampler) vllm(ctx context.Context) (map[string]float64, error) {
	body, err := s.get(ctx, s.llmURL+"/metrics")
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return parseMetrics(body)
}

func parseMetrics(r io.Reader) (map[string]float64, error) {
	out := map[string]float64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		name, rest := line, ""
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name, rest = line[:i], line[i:]
		}
		if strings.HasPrefix(rest, "{") {
			if j := strings.Index(rest, "}"); j >= 0 {
				rest = rest[j+1:]
			}
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue
		}
		out[name] += v
	}
	return out, sc.Err()
}

type gpuReading struct {
	Util       *float64 `json:"util"`
	MemUsed    *float64 `json:"mem_used_mib"`
	MemTotal   *float64 `json:"mem_total_mib"`
	Power      *float64 `json:"power_w"`
	PowerLimit *float64 `json:"power_limit_w"`
	Temp       *float64 `json:"temp_c"`
}

func (s *Sampler) gpu(ctx context.Context) (gpuReading, error) {
	body, err := s.get(ctx, s.statsURL)
	if err != nil {
		return gpuReading{}, err
	}
	defer body.Close()
	var out struct {
		GPUs []gpuReading `json:"gpus"`
	}
	if err := json.NewDecoder(io.LimitReader(body, 1<<16)).Decode(&out); err != nil {
		return gpuReading{}, err
	}
	if len(out.GPUs) == 0 {
		return gpuReading{}, fmt.Errorf("no gpus")
	}
	return out.GPUs[0], nil
}

func (s *Sampler) get(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp.Body, nil
}
