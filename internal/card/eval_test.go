package card

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/llm"
)

// TestEval runs real appointments through a running LLM, card and template,
// and checks each result against what was and was not said. It is skipped
// unless AURA_LLM_URL and AURA_EVAL are set:
//
//	AURA_LLM_URL=http://127.0.0.1:8000 AURA_EVAL=/path/cases.json \
//	    go test ./internal/card -run Eval -v -timeout 30m
//
// cases.json is a list of cases; paths in it are relative to the file. The
// transcripts are real appointments, so the set lives outside the repository.
//
//	[{"name": "rat", "transcript": "rat.json", "template": "clinic.txt",
//	  "checks": [{"in": "card", "re": "пневмоторакс", "absent": true},
//	             {"in": "layout", "re": "ЧДД:[^\\n]*84"}]}]
//
// The card and the laid-out text of every case are written next to cases.json,
// in out/<AURA_EVAL_LABEL or "run">/.
func TestEval(t *testing.T) {
	url, path := os.Getenv("AURA_LLM_URL"), os.Getenv("AURA_EVAL")
	if url == "" || path == "" {
		t.Skip("set AURA_LLM_URL and AURA_EVAL to run the eval set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name       string `json:"name"`
		Transcript string `json:"transcript"`
		Template   string `json:"template"`
		Checks     []struct {
			In     string `json:"in"`
			Re     string `json:"re"`
			Absent bool   `json:"absent"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	out := filepath.Join(dir, "out", envOr("AURA_EVAL_LABEL", "run"))
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	g := NewGenerator(llm.NewClient(url, envOr("AURA_LLM_MODEL", "t-lite"), 10*time.Minute), VetAppointment)

	passed, total := 0, 0
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			ctx := context.Background()
			lines := readLines(t, filepath.Join(dir, c.Transcript))
			started := time.Now()
			roles, err := g.Roles(ctx, lines)
			if err != nil {
				t.Fatal(err)
			}
			made, err := g.Make(ctx, lines, roles, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			cardSeconds := time.Since(started).Seconds()
			texts := map[string]string{"card": made.Text}
			layoutSeconds := 0.0
			if c.Template != "" {
				tpl, err := os.ReadFile(filepath.Join(dir, c.Template))
				if err != nil {
					t.Fatal(err)
				}
				started = time.Now()
				texts["layout"], err = g.Layout(ctx, string(tpl), made.Text, TranscriptLines(lines, made.Roles))
				if err != nil {
					t.Fatal(err)
				}
				layoutSeconds = time.Since(started).Seconds()
			}
			for in, text := range texts {
				_ = os.WriteFile(filepath.Join(out, c.Name+"."+in+".txt"), []byte(text+"\n"), 0o644)
			}
			t.Logf("card %.1fs, layout %.1fs", cardSeconds, layoutSeconds)
			for _, ch := range c.Checks {
				total++
				text, ok := texts[ch.In]
				if !ok {
					t.Errorf("no %s to check %q in", ch.In, ch.Re)
					continue
				}
				found := regexp.MustCompile("(?i)" + ch.Re).MatchString(text)
				if found == ch.Absent {
					what := "missing"
					if ch.Absent {
						what = "present"
					}
					t.Errorf("%s: %s %q", ch.In, what, ch.Re)
					continue
				}
				passed++
			}
		})
	}
	t.Logf("checks passed: %d of %d; texts in %s", passed, total, out)
}

func readLines(t *testing.T, path string) []Line {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tr struct {
		Phrases []Line `json:"phrases"`
	}
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatal(err)
	}
	for i := range tr.Phrases {
		tr.Phrases[i].Text = strings.TrimSpace(tr.Phrases[i].Text)
	}
	if len(tr.Phrases) == 0 {
		t.Fatal(fmt.Errorf("%s: no phrases", path))
	}
	return tr.Phrases
}
