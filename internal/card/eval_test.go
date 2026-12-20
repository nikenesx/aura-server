package card

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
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
		// Recommendations is the recommendations template, checked as "recs".
		Recommendations string `json:"recommendations"`
		// Card, when set, is a card made before: only the layout is run.
		Card string `json:"card"`
		// Meta, when set, is what the appointment knew beside the recording:
		// {"patient": {…, "history": {…}}, "created": …}.
		Meta   string `json:"meta"`
		Checks []struct {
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
	if os.Getenv("AURA_EVAL_DEBUG") != "" {
		slog.SetLogLoggerLevel(slog.LevelDebug) // every fact and why it was kept or not
	}
	g := NewGenerator(llm.NewClient(url, envOr("AURA_LLM_MODEL", "t-lite"), 10*time.Minute), VetAppointment)
	var drugs *Drugs // AURA_EVAL_DRUGS: the clinic's drug list, as the worker uses it
	if list := os.Getenv("AURA_EVAL_DRUGS"); list != "" {
		var err error
		if drugs, err = LoadDrugs(list); err != nil {
			t.Fatal(err)
		}
	}

	passed, total := 0, 0
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			ctx := context.Background()
			lines, fixes := drugs.Correct(readLines(t, filepath.Join(dir, c.Transcript)))
			started := time.Now()
			made := readCard(t, dir, c.Card)
			if made == nil {
				roles, err := g.Roles(ctx, lines)
				if err != nil {
					t.Fatal(err)
				}
				if made, err = g.Make(ctx, lines, roles, readPatient(t, dir, c.Meta), nil); err != nil {
					t.Fatal(err)
				}
				AddDrugFixes(made, fixes)
			}
			cardSeconds := time.Since(started).Seconds()
			texts := map[string]string{"card": made.Text}
			rest := ""
			started = time.Now()
			for kind, name := range map[string]string{KindCard: c.Template, KindRecommendations: c.Recommendations} {
				if name == "" {
					continue
				}
				tpl, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				d, err := g.Layout(ctx, LayoutRequest{Kind: kind, Template: string(tpl), Card: made, Lines: lines, Roles: made.Roles})
				if err != nil {
					t.Fatal(err)
				}
				in := map[string]string{KindCard: "layout", KindRecommendations: "recs"}[kind]
				texts[in] = d.Text()
				for _, it := range d.Rest {
					rest += it.Text + "\n"
				}
				texts[in+".blocks"] = showBlocks(d, lines)
				raw, _ := json.MarshalIndent(d, "", " ")
				texts[in+".doc"] = string(raw)
			}
			layoutSeconds := time.Since(started).Seconds()
			// What the doctor sees: both laid-out texts with what is listed under them.
			texts["final"] = texts["layout"] + "\n" + rest + "\n" + texts["recs"]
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

// showBlocks writes the filled blocks with the phrases each one points at, for
// reading by eye.
func showBlocks(d *Doc, lines []Line) string {
	var b strings.Builder
	say := func(sources []int) {
		for _, i := range sources {
			fmt.Fprintf(&b, "      [%d] %s\n", i, clipRunes(lines[i].Text, 160))
		}
	}
	for _, bl := range d.Blocks {
		if bl.Value != "" {
			fmt.Fprintf(&b, "%s => %s\n", lastLine(bl.Head), bl.Value)
			say(bl.Sources)
		}
	}
	for _, it := range d.Rest {
		fmt.Fprintf(&b, "REST %s\n", it.Text)
		say(it.Sources)
	}
	return b.String()
}

func readPatient(t *testing.T, dir, name string) *Patient {
	t.Helper()
	if name == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Created time.Time       `json:"created"`
		Patient json.RawMessage `json:"patient"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	var p *Patient
	if err := json.Unmarshal(meta.Patient, &p); err != nil || p == nil {
		return nil
	}
	var h struct {
		History *History `json:"history"`
	}
	_ = json.Unmarshal(meta.Patient, &h)
	p.At, p.History = meta.Created, h.History
	return p
}

func readCard(t *testing.T, dir, name string) *Card {
	t.Helper()
	if name == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c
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
