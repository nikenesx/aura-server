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
	"sync"
	"unicode/utf8"

	"github.com/nikenesx/aura-server/internal/llm"
)

// LayoutPromptVersion is part of the hash of a laid-out card: a new prompt
// makes the stored ones stale.
const LayoutPromptVersion = "template_v5"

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
func LayoutHash(template, text, transcript string) string {
	sum := sha256.Sum256([]byte(LayoutPromptVersion + "\x00" + template + "\x00" + text + "\x00" + transcript))
	return hex.EncodeToString(sum[:])
}

// ErrEmptyLayout means the model answered with nothing to paste.
var ErrEmptyLayout = errors.New("the model returned an empty card")

// transcriptMax bounds the transcript shown beside the card, in characters.
const transcriptMax = 20000

// TranscriptText renders a stored transcript ({"phrases":[{"speaker","text"}]})
// as lines "врач: ...", for the model to look in when the card is too short
// for a template's field. Empty when it cannot be read.
func TranscriptText(transcript, roles json.RawMessage) string {
	var tr struct {
		Phrases []Line `json:"phrases"`
	}
	if json.Unmarshal(transcript, &tr) != nil {
		return ""
	}
	var byID map[string]string
	if len(roles) > 0 {
		_ = json.Unmarshal(roles, &byID)
	}
	return TranscriptLines(tr.Phrases, byID)
}

// TranscriptLines is TranscriptText for phrases already read.
func TranscriptLines(lines []Line, roles map[string]string) string {
	var b strings.Builder
	for _, p := range lines {
		who := p.Speaker
		if title := roleTitles[roles[p.Speaker]]; title != "" {
			who = title
		}
		fmt.Fprintf(&b, "%s: %s\n", who, strings.TrimSpace(p.Text))
	}
	return strings.TrimSpace(b.String())
}

func clipTranscript(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > transcriptMax {
		return string(r[:transcriptMax])
	}
	return s
}

// Layout lays the card's text out by the clinic's template. The model only
// moves what the card already says (or, for details the card left out, what
// the doctor said in the transcript) into the template's structure. A template
// with placeholders ({{{textarea}}}, {{{textfield}}}, as VetManager writes them)
// is filled slot by slot and keeps its own text exactly; any other is
// rewritten by the model in its structure.
func (g *Generator) Layout(ctx context.Context, template, cardText, transcript string) (string, error) {
	template, cardText, transcript = strings.TrimSpace(template), strings.TrimSpace(cardText), clipTranscript(transcript)
	if template == "" || cardText == "" {
		return "", ErrEmptyLayout
	}
	if slots := parseSlots(template); len(slots) > 0 && len(slots) <= maxSlots {
		return g.fillSlots(ctx, template, slots, cardText, transcript)
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"text": map[string]any{"type": "string"}},
		"required":             []string{"text"},
		"additionalProperties": false,
	}
	messages := []llm.Message{
		{Role: "system", Content: layoutPrompt},
		{Role: "user", Content: "ШАБЛОН:\n" + template + "\n\nКАРТА:\n" + cardText + transcriptBlock(transcript)},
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

const slotsPrompt = `Ты заполняешь шаблон карты ветеринарного приёма данными приёма.
На входе список полей шаблона (номер, тип и вопрос), КАРТА приёма (сжатая сводка) и, если есть, РАСШИФРОВКА приёма. Для каждого поля верни объект {"n": номер поля, "answer": ответ}.

Правила:
1. answer — это ТОЛЬКО данные приёма, относящиеся к вопросу. Никогда не повторяй в answer сам вопрос, номер поля или слова «поле», «абзац», «строка».
2. Сначала ищи в КАРТЕ. Если там для поля ничего нет, поищи в РАСШИФРОВКЕ: если врач прямо сказал (ЧСС, ЧДД, СНК, тургор, слизистые, лимфоузлы, кожа и шерсть, рефлексы, пальпация, аускультация и т. п.), возьми его слова. Слова владельца годятся только для истории и анамнеза.
3. Ничего не выдумывай и не домысливай: ни дозировок, ни диагнозов, ни цифр, которых нет ни в карте, ни в расшифровке. Нормой («норма», «без патологии») можно ответить, только если врач так сказал.
4. Если сведений для поля нет, answer равен "—". Поля «да/нет» заполняй, только если это прямо сказано; иначе "—".
5. Формулировки врача не переписывай: сохраняй его слова, цифры и единицы.
6. Пометки капсом в вопросе (например "НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ") — указания клиники врачу, а не данные: не пересказывай их.
7. Тип «строка» — короткий ответ в одну строку. Тип «абзац» — ответ из нескольких предложений.
8. Если в вопросе поля через «/» или «\» перечислены готовые варианты (например «да/нет», «патология/норма»), answer — один из них, без повтора самих вариантов («да», «норма»); если ничего не сказано — "—". Короткую деталь можно добавить после варианта («да, один раз»).
9. Один факт может стоять в нескольких полях: шаблон клиники сам повторяет жалобы, историю и осмотр в разных разделах. Если факт относится к вопросу поля, укажи его и там, не пропускай поле только потому, что факт уже назван выше. Простой текст, без разметки.

Пример. Поле 1 (абзац): «Жалобы:», поле 2 (строка): «Рвота: да/нет». Карта: «Жалобы: чешется ухо». Расшифровка: «владелец: рвоты нет». Ответ: [{"n":1,"answer":"Чешется ухо"},{"n":2,"answer":"—"}].`

func transcriptBlock(transcript string) string {
	if transcript == "" {
		return ""
	}
	return "\n\nРАСШИФРОВКА:\n" + transcript
}

// slotBatch is how many fields go to the model at once: a small model keeps
// every answer when it has a dozen to give, and loses the tail of forty.
const slotBatch = 12

// fillSlots asks the model for the answer to every placeholder, a few fields
// at a time and the batches side by side, and puts them into the template,
// which keeps its own words, order and notes untouched.
func (g *Generator) fillSlots(ctx context.Context, template string, slots []slot, cardText, transcript string) (string, error) {
	labels := make([]string, len(slots))
	for i, sl := range slots {
		labels[i] = sl.label
	}
	answers := make([]string, len(slots))
	type batch struct{ from, to int }
	var batches []batch
	for from := 0; from < len(slots); from += slotBatch {
		batches = append(batches, batch{from, min(from+slotBatch, len(slots))})
	}
	errs := make([]error, len(batches))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for bi, b := range batches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := g.fillBatch(ctx, slots, b.from, b.to, cardText, transcript)
			if err != nil {
				errs[bi] = err
				return
			}
			mu.Lock()
			for i, a := range got {
				answers[b.from+i] = cleanAnswer(a, labels)
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}
	return fillTemplate(template, slots, answers), nil
}

// fillBatch answers the fields from..to-1; the result is by position.
func (g *Generator) fillBatch(ctx context.Context, slots []slot, from, to int, cardText, transcript string) ([]string, error) {
	var q strings.Builder
	for i := from; i < to; i++ {
		kind := "абзац"
		if slots[i].line {
			kind = "строка"
		}
		fmt.Fprintf(&q, "Поле %d (%s): «%s»\n", i+1, kind, strings.Join(strings.Fields(slots[i].label), " "))
	}
	n := to - from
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
			"type": "array", "items": item, "minItems": n, "maxItems": n,
		}},
		"required":             []string{"slots"},
		"additionalProperties": false,
	}
	messages := []llm.Message{
		{Role: "system", Content: slotsPrompt},
		{Role: "user", Content: "ПОЛЯ ШАБЛОНА:\n" + q.String() + "\nКАРТА:\n" + cardText + transcriptBlock(transcript)},
	}
	sampling := llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: slotMaxTokens}
	raw, err := g.call(ctx, func() (json.RawMessage, error) {
		return g.model.JSONStream(ctx, messages, "card_slots", schema, sampling, nil)
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Slots []struct {
			N      int    `json:"n"`
			Answer string `json:"answer"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode template slots: %w", err)
	}
	answers := make([]string, n)
	for i, a := range out.Slots {
		k := a.N - 1 - from
		if k < 0 || k >= n {
			k = i // a wrong number: the position is the better guess
		}
		if k < n {
			answers[k] = a.Answer
		}
	}
	return answers, nil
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
		head := template[prev:sl.start]
		if sl.line {
			// "Рвота: да/нет <поле>" becomes "Рвота: да": the ready choices give way to the answer.
			head = withoutChoices(head)
		}
		b.WriteString(head)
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

// choicesRe is a run of words joined by "/" or "\" at the very end of a line
// of the template, right before a field: "да/нет", "патология\норма".
var choicesRe = regexp.MustCompile(`[\p{L}-]+(?:[ \t]*[/\\][ \t]*[\p{L}-]+)+[ \t]*$`)

// withoutChoices drops the choices the clinic printed before a one-line field.
func withoutChoices(head string) string {
	lineStart := strings.LastIndexAny(head, "\r\n") + 1
	loc := choicesRe.FindStringIndex(head[lineStart:])
	if loc == nil {
		return head
	}
	return head[:lineStart+loc[0]]
}
