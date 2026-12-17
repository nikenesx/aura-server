package card

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/nikenesx/aura-server/internal/llm"
)

// Asked for prescriptions in a part that has none, the model still finds some:
// the owner's habits, the doctor's question, what another clinic advised. So
// every fact is read once more against its own phrases, away from the rest of
// the talk.

// confirmBatch is how many facts are judged in one request.
const confirmBatch = 8

// Answers about a fact.
const (
	confirmYes  = "yes"
	confirmPast = "past"
	confirmNo   = "no"
)

const confirmPrompt = `Ты сверяешь записи карты ветеринарного приёма с тем, что было сказано. Под каждой записью — фразы расшифровки, по которым её сделали. Расшифровка автоматическая: слова и названия в ней бывают искажены, это не ошибка записи.

Для записей о жалобах, анамнезе и осмотре:
- "yes" — в фразах это сказано о животном на приёме;
- "no" — в фразах такого нет: врач только спросил, а ответа нет, сказано обратное, или речь о других животных.
Для диагнозов, прогноза, исследований и рекомендаций:
- "yes" — врач сказал это о животном на приёме сейчас: поставил диагноз, советует исследование, назначил или посоветовал. Совет «можно», «желательно», «если станет хуже, то…» — тоже "yes";
- "past" — это рассказ о прошлом или о том, как владелец делает сам: прежнее лечение, старые болезни, чужие советы, просьба или вопрос владельца;
- "no" — в фразах такого нет: врач только спросил, отговорил или отменил, говорил о других животных, или в записи есть препарат, доза, срок или болезнь, которых в фразах нет.
Ответ — объект: номер записи и выбранное слово.`

// confirm judges the facts; the answer is by index in facts.
// A batch that fails is left unjudged: the other checks still stand.
func (g *Generator) confirm(ctx context.Context, facts []found, lines []Line, roles map[string]string) (map[int]string, error) {
	titles := map[string]string{}
	for _, s := range g.template.Sections {
		for _, f := range s.Fields {
			titles[f.Key] = f.Title
		}
	}
	var ask []int
	for i, f := range facts {
		if !slices.Contains(headerFields, f.Field) && f.Field != "weight" && f.Field != "temperature" {
			ask = append(ask, i)
		}
	}
	out := map[int]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var down error
	limit := make(chan struct{}, partParallel)
	for batch := range slices.Chunk(ask, confirmBatch) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			var b strings.Builder
			var props orderedProps
			var required []string
			for n, i := range batch {
				f, key := facts[i], itoa(n+1)
				fmt.Fprintf(&b, "Запись %s. %s: %s\nФразы:\n", key, titles[f.Field], f.Text)
				shown := map[int]bool{}
				for _, s := range f.Sources {
					for j := max(0, s-1); j <= min(len(lines)-1, s+1); j++ {
						shown[j] = true
					}
				}
				for j := range lines {
					if shown[j] {
						b.WriteString(spokenLines(lines, roles, j, j+1))
					}
				}
				b.WriteString("\n")
				props.set(key, map[string]any{"type": "string", "enum": []string{confirmYes, confirmPast, confirmNo}})
				required = append(required, key)
			}
			var got map[string]string
			err := g.ask(ctx, "confirm_facts", confirmPrompt, b.String(),
				map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, 200, &got)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if down == nil && errors.Is(err, llm.ErrUnavailable) {
					down = err
				}
				slog.Warn("facts were not confirmed", "facts", len(batch), "error", err)
				return
			}
			for n, i := range batch {
				out[i] = got[itoa(n+1)]
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, down
}
