package review

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
)


// Model is the part of llm.Client the generator needs.
type Model = card.Model

// Input is what a review looks at.
type Input struct {
	// Lines is the transcript, Roles says who in it is who.
	Lines []card.Line
	Roles map[string]string
	// Card is the card as the doctor has it now, edits included.
	Card *card.Card
	// Patient is the clinic record's header and, in its History, the earlier
	// appointments: the model gets nothing else of the record.
	Patient *card.Patient
}

// reviewMaxTokens leaves room for a review of the most findings the schema allows.
const reviewMaxTokens = 3072

// expectedReviewTokens is a typical reply's length, for the progress bar.
const expectedReviewTokens = 700

// DefaultMaxPromptTokens is where the transcript is left out of the prompt
// (about 70% of the 32k context vLLM runs with by default).
const DefaultMaxPromptTokens = 20000

type Generator struct {
	model           Model
	modelName       string
	sampling        llm.Sampling
	maxPromptTokens int
}

// NewGenerator makes a generator. modelName is only recorded with each review.
// Prompts over maxPromptTokens go without the transcript; 0 takes the default.
func NewGenerator(model Model, modelName string, maxPromptTokens int) *Generator {
	if maxPromptTokens <= 0 {
		maxPromptTokens = DefaultMaxPromptTokens
	}
	return &Generator{
		model:     model,
		modelName: modelName,
		// Picking from a list and quoting: no room for invention.
		sampling:        llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: reviewMaxTokens},
		maxPromptTokens: maxPromptTokens,
	}
}

func (g *Generator) ModelName() string { return g.modelName }

// Make asks the model for findings and returns them after the guards, behind
// the rules' own. An llm.ErrUnavailable is passed on as it is: the caller
// decides how long to wait for the model. onProgress, when set, gets 0..1.
func (g *Generator) Make(ctx context.Context, in Input, rules []Item, onProgress func(float64)) (Output, error) {
	mode := ModeFull
	var notes []string
	msgs := messages(in, len(in.Lines) > 0)
	if len(in.Lines) > 0 && estimateTokens(msgs) > g.maxPromptTokens && in.Patient != nil && !in.Patient.History.Empty() {
		// The history goes first: it is background, the transcript is the visit.
		in = in.withoutHistory()
		notes = append(notes, "Прошлые приёмы не вошли в запрос к ИИ: он их не учитывал.")
		msgs = messages(in, true)
	}
	// The card against the conversation needs no model and no room in its
	// context: it runs whenever there is a transcript.
	rules = append(slices.Clone(rules), Discrepancies(in.Card, in.Lines)...)
	if len(in.Lines) == 0 || estimateTokens(msgs) > g.maxPromptTokens {
		// Everything the model says is checked against the transcript; with
		// the card alone none of it could be, so it is not asked.
		if len(in.Lines) == 0 {
			notes = append(notes, "Расшифровки нет: показаны только автоматические проверки.")
		} else {
			notes = append(notes, "Расшифровка слишком длинная для ИИ: показаны только автоматические проверки.")
		}
		return Output{Items: number(slices.Clone(rules)), Mode: ModeCardOnly, Note: strings.Join(notes, " ")}, nil
	}

	var onToken func(int)
	if onProgress != nil {
		onToken = func(n int) { onProgress(min(float64(n)/expectedReviewTokens, 0.95)) }
	}
	raw, err := g.model.JSONStream(ctx, msgs, "card_review", responseSchema, g.sampling, onToken)
	if err != nil {
		return Output{}, err
	}
	var r reply
	if err := json.Unmarshal(raw, &r); err != nil {
		return Output{}, fmt.Errorf("decode review: %w", err)
	}

	out := Output{Mode: mode, Note: strings.Join(notes, " ")}
	items, dropped := newGuard(in.Lines, in.Card, rules).assemble(r)
	out.Items, out.Dropped = items, dropped
	slog.Info("review made", "mode", mode, "items", len(items), "rules", len(rules), "dropped", dropped)
	return out, nil
}

// withoutHistory is the input with the patient's earlier appointments left out.
func (in Input) withoutHistory() Input {
	if in.Patient != nil {
		p := *in.Patient
		p.History = nil
		in.Patient = &p
	}
	return in
}

// RulesOnly is the review when the model cannot be used: the rules' findings
// and a note saying so.
func RulesOnly(rules []Item, note string) Output {
	items := make([]Item, len(rules))
	copy(items, rules)
	return Output{Items: number(items), Mode: ModeRulesOnly, Note: note}
}
