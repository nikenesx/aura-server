package review

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
)

// TestLiveReview makes the card and then the review of a real transcript with a
// running LLM, and prints both: the way to judge the prompt and the guards by
// eye before a release. It is skipped unless AURA_LLM_URL is set:
//
//	AURA_LLM_URL=http://127.0.0.1:8000 AURA_TRANSCRIPT=result.json \
//	    go test ./internal/review -run Live -v
//
// AURA_TRANSCRIPT is what bench.py --result writes.
func TestLiveReview(t *testing.T) {
	url, path := os.Getenv("AURA_LLM_URL"), os.Getenv("AURA_TRANSCRIPT")
	if url == "" || path == "" {
		t.Skip("set AURA_LLM_URL and AURA_TRANSCRIPT to run against a real model")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var transcript struct {
		Phrases []struct {
			Speaker string `json:"speaker"`
			Text    string `json:"text"`
		} `json:"phrases"`
	}
	if err := json.Unmarshal(raw, &transcript); err != nil {
		t.Fatal(err)
	}
	lines := make([]card.Line, len(transcript.Phrases))
	for i, p := range transcript.Phrases {
		lines[i] = card.Line{Speaker: p.Speaker, Text: p.Text}
	}

	name := os.Getenv("AURA_LLM_MODEL")
	if name == "" {
		name = "t-lite"
	}
	model := llm.NewClient(url, name, 10*time.Minute)
	ctx := context.Background()
	cards := card.NewGenerator(model, card.VetAppointment)
	roles, err := cards.Roles(ctx, lines)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cards.Make(ctx, lines, roles, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	out, err := NewGenerator(model, name, 0).Make(ctx, Input{Lines: lines, Roles: roles, Card: c}, Rules(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d phrases, review in %.1fs, mode %s, %d findings, %d dropped by the guards\n\n%s",
		len(lines), time.Since(started).Seconds(), out.Mode, len(out.Items), out.Dropped, c.Text)
	for _, it := range out.Items {
		t.Logf("[%s] %s/%s/%s: %s\n    %s\n    sources %v next %v", it.ID, it.Origin, it.Category, it.Severity, it.Title, it.Detail, it.Sources, it.NextSteps)
	}
}
