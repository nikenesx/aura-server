package gpustats

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSamplerReadsTheModelServerAndTheCard(t *testing.T) {
	var tokens atomic.Int64
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		n := tokens.Add(1500)
		fmt.Fprintf(w, `# HELP vllm:num_requests_running running
vllm:num_requests_running{engine="0",model_name="t-lite"} 3.0
vllm:num_requests_waiting{engine="0",model_name="t-lite"} 1.0
vllm:kv_cache_usage_perc{engine="0",model_name="t-lite"} 0.25
vllm:prompt_tokens_total{engine="0",model_name="t-lite"} %d
vllm:generation_tokens_total{engine="0",model_name="t-lite"} %d
`, n, n/10)
	}))
	defer llm.Close()
	gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"gpus":[{"util":87,"mem_used_mib":17510,"mem_total_mib":24564,"power_w":312.5,"power_limit_w":450,"temp_c":61}]}`)
	}))
	defer gpu.Close()

	s := New(llm.URL, gpu.URL)
	s.sample(context.Background())
	s.last.at = s.last.at.Add(-10 * time.Second) // ten seconds between the readings
	s.sample(context.Background())
	got := s.Samples()
	if len(got) != 2 {
		t.Fatalf("%d samples", len(got))
	}
	first, second := got[0], got[1]
	if first.PromptTPS != nil {
		t.Fatal("a rate needs two readings")
	}
	if *second.Running != 3 || *second.Waiting != 1 || *second.KVCache != 0.25 || *second.GPUUtil != 87 || *second.PowerW != 312.5 {
		t.Fatalf("sample %+v", second)
	}
	if *second.PromptTPS < 140 || *second.PromptTPS > 160 {
		t.Fatalf("prompt tokens per second %v, want about 150", *second.PromptTPS)
	}
}

func TestSamplerKeepsGoingWhenTheServerIsDown(t *testing.T) {
	s := New("http://127.0.0.1:1", "http://127.0.0.1:1/")
	s.sample(context.Background())
	got := s.Samples()
	if len(got) != 1 || got[0].Running != nil || got[0].GPUUtil != nil {
		t.Fatalf("%+v", got)
	}
}

func TestSamplerForgetsReadingsOlderThanADay(t *testing.T) {
	s := New("http://127.0.0.1:1", "")
	s.samples = []Sample{{At: time.Now().Add(-25 * time.Hour)}, {At: time.Now().Add(-time.Hour)}}
	s.sample(context.Background())
	if got := s.Samples(); len(got) != 2 {
		t.Fatalf("%d samples kept", len(got))
	}
}
