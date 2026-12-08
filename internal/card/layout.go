package card

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nikenesx/aura-server/internal/llm"
)

// LayoutPromptVersion is part of the hash of a laid-out card: a new prompt
// makes the stored ones stale.
const LayoutPromptVersion = "template_v3"

// layoutMaxTokens bounds the laid-out card: it is the card's own text again.
const layoutMaxTokens = 6144

const layoutPrompt = `Ты переносишь готовую карту ветеринарного приёма в шаблон карты клиники.
На входе два блока: ШАБЛОН (так клиника заполняет карту приёма в своей системе) и КАРТА (уже проверенный текст приёма).

Правила:
1. Ответ — текст карты по структуре шаблона: те же разделы и заголовки в том же порядке, что в шаблоне. Подсказки и пояснения шаблона (в скобках, прочерки, многоточия, "введите...") заменяй содержимым или убирай.
2. Бери факты ТОЛЬКО из КАРТЫ. Ничего не добавляй, не выдумывай, не домысливай: ни дозировок, ни диагнозов, ни цифр, которых в карте нет.
3. Раздел шаблона, для которого в карте нет сведений, оставь с заголовком и значением "—".
4. Сведения из карты, которым в шаблоне нет места, не теряй: добавь их в конце отдельным разделом "Прочее" (только если такие есть).
5. Формулировки врача не переписывай: перенося факт, сохраняй его слова, цифры и единицы.
6. Верни простой текст без разметки (HTML, markdown, звёздочек), заголовки в виде "Заголовок:" как в шаблоне.`

// LayoutHash identifies a template together with the card text it is laid out
// from, so a stored result is used only while both are unchanged.
func LayoutHash(template, text string) string {
	sum := sha256.Sum256([]byte(LayoutPromptVersion + "\x00" + template + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

// ErrEmptyLayout means the model answered with nothing to paste.
var ErrEmptyLayout = errors.New("the model returned an empty card")

// Layout lays the card's text out by the clinic's template. The model only
// moves what the card already says into the template's structure. A template
// with placeholders ({{{textarea}}}, {{{textfield}}}, as VetManager writes them)
// is filled slot by slot and keeps its own text exactly; any other is
// rewritten by the model in its structure.
func (g *Generator) Layout(ctx context.Context, template, cardText string) (string, error) {
	template, cardText = strings.TrimSpace(template), strings.TrimSpace(cardText)
	if template == "" || cardText == "" {
		return "", ErrEmptyLayout
	}
	if slots := parseSlots(template); len(slots) > 0 && len(slots) <= maxSlots {
		return g.fillSlots(ctx, template, slots, cardText)
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"text": map[string]any{"type": "string"}},
		"required":             []string{"text"},
		"additionalProperties": false,
	}
	messages := []llm.Message{
		{Role: "system", Content: layoutPrompt},
		{Role: "user", Content: "ШАБЛОН:\n" + template + "\n\nКАРТА:\n" + cardText},
	}
	sampling := llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: layoutMaxTokens}
	raw, err := g.call(ctx, func() (json.RawMessage, error) {
		return g.model.JSONStream(ctx, messages, "card_by_template", schema, sampling, nil)
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode laid-out card: %w", err)
	}
	out.Text = strings.TrimSpace(out.Text)
	if out.Text == "" {
		return "", ErrEmptyLayout
	}
	return out.Text, nil
}

// maxSlots bounds a template's placeholders: more are left to the free layout.
const maxSlots = 150

// slotMaxTokens leaves room for an answer in every slot of a long template.
const slotMaxTokens = 4096

// labelMax is how much of the template before a placeholder is shown to the
// model as the question: a section's heading and the question itself.
const labelMax = 300

var slotRe = regexp.MustCompile(`(?i)\{\{\{\s*(textarea|textfield)\s*\}\}\}`)

// slot is one placeholder of a template: where it is, what is asked before it,
// and whether the answer is a line (a textfield) or a paragraph.
type slot struct {
	start, end int
	label      string
	line       bool
}

// parseSlots finds the placeholders of a template and, for each, the text
// before it back to the previous one.
func parseSlots(template string) []slot {
	var out []slot
	prev := 0
	for _, m := range slotRe.FindAllStringSubmatchIndex(template, -1) {
		label := strings.TrimSpace(template[prev:m[0]])
		if n := utf8.RuneCountInString(label); n > labelMax {
			label = string([]rune(label)[n-labelMax:])
		}
		out = append(out, slot{
			start: m[0], end: m[1], label: label,
			line: strings.EqualFold(template[m[2]:m[3]], "textfield"),
		})
		prev = m[1]
	}
	return out
}

const slotsPrompt = `Ты заполняешь шаблон карты ветеринарного приёма данными из готовой карты.
На входе список полей шаблона (номер, тип и вопрос) и КАРТА приёма. Для каждого поля верни объект {"n": номер поля, "answer": ответ}.

Правила:
1. answer — это ТОЛЬКО данные из карты, относящиеся к вопросу. Никогда не повторяй в answer сам вопрос, номер поля или слова «поле», «абзац», «строка».
2. Бери факты ТОЛЬКО из КАРТЫ. Ничего не выдумывай и не домысливай: ни дозировок, ни диагнозов, ни цифр, которых в карте нет.
3. Если в карте нет сведений для поля, answer равен "—".
4. Формулировки врача не переписывай: сохраняй его слова, цифры и единицы.
5. Пометки капсом в вопросе (например "НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ") — указания клиники врачу, а не данные: не пересказывай их.
6. Тип «строка» — короткий ответ в одну строку. Тип «абзац» — ответ из нескольких предложений.
7. Не повторяй один и тот же факт в нескольких полях без необходимости. Простой текст, без разметки.

Пример. Поле 1 (абзац): «Жалобы:», поле 2 (строка): «Рвота: да/нет». Карта: «Жалобы: чешется ухо. Рвоты нет». Ответ: [{"n":1,"answer":"Чешется ухо"},{"n":2,"answer":"нет"}].`

// fillSlots asks the model for the answer to every placeholder and puts them
// into the template, which keeps its own words, order and notes untouched.
func (g *Generator) fillSlots(ctx context.Context, template string, slots []slot, cardText string) (string, error) {
	var q strings.Builder
	for i, sl := range slots {
		kind := "абзац"
		if sl.line {
			kind = "строка"
		}
		fmt.Fprintf(&q, "Поле %d (%s): «%s»\n", i+1, kind, strings.Join(strings.Fields(sl.label), " "))
	}
	item := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"n":      map[string]any{"type": "integer"},
			"answer": map[string]any{"type": "string"},
		},
		"required":             []string{"n", "answer"},
		"additionalProperties": false,
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{"slots": map[string]any{
			"type": "array", "items": item, "minItems": len(slots), "maxItems": len(slots),
		}},
		"required":             []string{"slots"},
		"additionalProperties": false,
	}
	messages := []llm.Message{
		{Role: "system", Content: slotsPrompt},
		{Role: "user", Content: "ПОЛЯ ШАБЛОНА:\n" + q.String() + "\nКАРТА:\n" + cardText},
	}
	sampling := llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: slotMaxTokens}
	raw, err := g.call(ctx, func() (json.RawMessage, error) {
		return g.model.JSONStream(ctx, messages, "card_slots", schema, sampling, nil)
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Slots []struct {
			N      int    `json:"n"`
			Answer string `json:"answer"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode template slots: %w", err)
	}
	labels := make([]string, len(slots))
	for i, sl := range slots {
		labels[i] = sl.label
	}
	answers := make([]string, len(slots))
	for i, a := range out.Slots {
		n := a.N - 1
		if n < 0 || n >= len(slots) {
			n = i // a wrong number: the position is the better guess
		}
		answers[n] = cleanAnswer(a.Answer, labels)
	}
	return fillTemplate(template, slots, answers), nil
}

var (
	// The type in brackets is required: an answer that starts with a number ("5 лет") is data.
	echoPrefix = regexp.MustCompile(`(?i)^\s*(?:(?:поле\s*)?\d+\s*[.)]?\s*)?[\[(]\s*(?:абзац|строка)\s*[\])]\s*:?\s*`)
	spaceRe    = regexp.MustCompile(`\s+`)
)

// cleanAnswer drops what a model sometimes does instead of answering: it
// repeats a question, with its number and type. What is left of such an answer,
// if anything, is not data.
func cleanAnswer(answer string, labels []string) string {
	answer = strings.TrimSpace(answer)
	if loc := echoPrefix.FindStringIndex(answer); loc != nil {
		answer = strings.TrimSpace(answer[loc[1]:])
	}
	norm := func(s string) string {
		return strings.ToLower(strings.Trim(spaceRe.ReplaceAllString(strings.TrimSpace(s), " "), " :«»\""))
	}
	a := norm(answer)
	if a == "" {
		return ""
	}
	for _, label := range labels {
		l := norm(label)
		if a == l || (len(a) >= 8 && strings.HasPrefix(l, a)) || (len(l) >= 8 && strings.HasPrefix(a, l)) {
			return ""
		}
	}
	return answer
}

// fillTemplate puts the answers into the placeholders. A missing or empty
// answer is "—"; a textfield's answer is one line.
func fillTemplate(template string, slots []slot, answers []string) string {
	var b strings.Builder
	prev := 0
	for i, sl := range slots {
		b.WriteString(template[prev:sl.start])
		answer := ""
		if i < len(answers) {
			answer = strings.TrimSpace(answers[i])
		}
		if sl.line {
			answer = strings.Join(strings.FieldsFunc(answer, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
		}
		if answer == "" {
			answer = "—"
		}
		b.WriteString(answer)
		prev = sl.end
	}
	b.WriteString(template[prev:])
	return strings.TrimSpace(b.String())
}
