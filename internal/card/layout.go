package card

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nikenesx/aura-server/internal/llm"
)

// LayoutPromptVersion is part of the hash of a laid-out card: a new prompt
// makes the stored ones stale.
const LayoutPromptVersion = "template_v8"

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

const slotsPrompt = `Ты переносишь данные приёма в шаблон карты клиники. Карта — это только то, что прозвучало на приёме: без выводов и догадок.
На входе список полей шаблона (номер, тип и вопрос), КАРТА приёма (строки [К1], [К2], …) и, если есть, РАСШИФРОВКА приёма (фразы [Р1], [Р2], …). Для каждого поля верни объект {"n": номер поля, "answer": ответ, "card": номера строк карты, "phrases": номера фраз расшифровки}.

Правила:
1. answer — только сведения, которые прямо отвечают на вопрос поля. Никогда не повторяй в answer сам вопрос, номер поля или слова «поле», «абзац», «строка».
2. Каждый ответ обязан ссылаться на строки карты (card) и/или фразы расшифровки (phrases), где это сказано. Проверка сверяет слова ответа с ними: ответ без ссылки или со словами, которых там нет, заменяется на "—".
3. Сначала ищи в КАРТЕ. Если там для поля ничего нет, поищи в РАСШИФРОВКЕ: если врач прямо сказал (ЧСС, ЧДД, СНК, тургор, слизистые, лимфоузлы, кожа и шерсть, рефлексы, пальпация, аускультация и т. п.), возьми его слова. Слова владельца годятся только для жалоб, истории и анамнеза.
4. Ничего не выдумывай и не домысливай: ни дозировок, ни диагнозов, ни цифр. «Норма», «без патологии», «нет» — только если так сказали. Если сведений нет, answer равен "—".
5. Показатель — только в своё поле: число дыханий не пиши в ЧСС, пульс не пиши в ЧДД. Если не сказано, к чему относится число, ставь "—".
6. Не путай время: «Лечение, проведённое ранее» и «препараты на постоянной основе» — то, что было до этого приёма; «Проведённые манипуляции на приёме» — что сделали на самом приёме (уколы, рентген, процедуры); назначения домой туда не пиши. Жалобы не пиши в поля о лечении.
7. Если у поля написано «бери только из: …», ссылайся только на эти строки карты (и на расшифровку, только если она там названа); других сведений для этого поля нет — тогда "—". Не переписывай в одно поле всю карту. В поле с вопросом о нескольких вещах (например, «комментарии врача: диф. диагнозы, план диагностики») пиши только то, о чём спрашивают, коротко.
8. Пометки капсом в вопросе (например "НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ") — указания клиники врачу, а не данные: не пересказывай их.
9. Тип «строка» — короткий ответ в одну строку. Тип «абзац» — ответ из нескольких предложений, факты через «; ».
10. Если в вопросе поля через «/» или «\\» перечислены готовые варианты (например «да/нет», «патология/норма»), answer — один из них, без повтора самих вариантов («да», «норма»); если ничего не сказано — "—". Короткую деталь можно добавить после варианта («да, один раз»).
11. Формулировки врача не переписывай: сохраняй его слова, цифры и единицы. Простой текст, без разметки.

Пример. Поле 1 (абзац): «Жалобы:», поле 2 (строка): «ЧСС:», поле 3 (строка): «Рвота: да/нет». Карта: «[К1] Жалобы: чешется ухо» и «[К2] Данные осмотра: дыхание 40 в минуту». Расшифровка: «[Р7] владелец: рвоты не было». Ответ: [{"n":1,"answer":"чешется ухо","card":[1],"phrases":[]},{"n":2,"answer":"—","card":[],"phrases":[]},{"n":3,"answer":"нет","card":[],"phrases":[7]}].`

func transcriptBlock(transcript string) string {
	if transcript == "" {
		return ""
	}
	return "\n\nРАСШИФРОВКА:\n" + transcript
}

// sourceLines splits text into the non-empty lines a slot answer may cite.
func sourceLines(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// numbered shows lines as "[К1] …" for the model to cite by number.
func numbered(prefix string, lines []string) string {
	var b strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&b, "[%s%d] %s\n", prefix, i+1, l)
	}
	return strings.TrimSpace(b.String())
}

// slotAnswer is one field's answer with what it cites: indexes into the card's
// lines followed by the transcript's.
type slotAnswer struct {
	text    string
	sources []int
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
	cardLines, phraseLines := sourceLines(cardText), sourceLines(transcript)
	all := make([]Line, 0, len(cardLines)+len(phraseLines))
	for _, l := range append(slices.Clone(cardLines), phraseLines...) {
		all = append(all, Line{Text: l})
	}
	ev := newEvidence(all)
	lineFields := cardLineFields(cardLines, g.template)
	// Each rule sees only the lines it may cite; the rest are blanked so the
	// indexes still match.
	scoped := map[*slotRule]*evidence{}
	for _, sl := range slots {
		r := ruleFor(sl.label)
		if r == nil || scoped[r] != nil {
			continue
		}
		lines := slices.Clone(all)
		for i := range lines {
			if !r.allows(i, len(cardLines), lineFields) {
				lines[i].Text = ""
			}
		}
		scoped[r] = newEvidence(lines)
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
			got, err := g.fillBatch(ctx, slots, b.from, b.to, cardLines, phraseLines, g.template)
			if err != nil {
				errs[bi] = err
				return
			}
			mu.Lock()
			for i, a := range got {
				sl := slots[b.from+i]
				answer, sources := cleanAnswer(a.text, labels), a.sources
				if r := ruleFor(sl.label); r != nil {
					answers[b.from+i] = r.guard(scoped[r], all, sl, answer, sources, len(cardLines), lineFields)
				} else {
					answers[b.from+i] = guardSlot(ev, all, sl, answer, sources)
				}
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
func (g *Generator) fillBatch(ctx context.Context, slots []slot, from, to int, cardLines, phraseLines []string, tpl Template) ([]slotAnswer, error) {
	var q strings.Builder
	for i := from; i < to; i++ {
		kind := "абзац"
		if slots[i].line {
			kind = "строка"
		}
		fmt.Fprintf(&q, "Поле %d (%s): «%s»", i+1, kind, strings.Join(strings.Fields(slots[i].label), " "))
		if r := ruleFor(slots[i].label); r != nil {
			fmt.Fprintf(&q, " — бери только из: %s", fieldTitles(r, tpl))
		}
		q.WriteString("\n")
	}
	n := to - from
	item := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"n":       map[string]any{"type": "integer"},
			"answer":  map[string]any{"type": "string"},
			"card":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "maxItems": maxSources},
			"phrases": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "maxItems": maxSources},
		},
		"required":             []string{"n", "answer", "card", "phrases"},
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
		{Role: "user", Content: "ПОЛЯ ШАБЛОНА:\n" + q.String() + "\nКАРТА:\n" + numbered("К", cardLines) + transcriptBlock(numbered("Р", phraseLines))},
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
			N       int    `json:"n"`
			Answer  string `json:"answer"`
			Card    []int  `json:"card"`
			Phrases []int  `json:"phrases"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode template slots: %w", err)
	}
	answers := make([]slotAnswer, n)
	for i, a := range out.Slots {
		k := a.N - 1 - from
		if k < 0 || k >= n {
			k = i // a wrong number: the position is the better guess
		}
		if k >= n {
			continue
		}
		var src []int
		for _, c := range a.Card {
			if c >= 1 && c <= len(cardLines) {
				src = append(src, c-1)
			}
		}
		for _, p := range a.Phrases {
			if p >= 1 && p <= len(phraseLines) {
				src = append(src, len(cardLines)+p-1)
			}
		}
		answers[k] = slotAnswer{text: a.Answer, sources: src}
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

// vitals are the template's fields for a measured value, with the words that
// must be in what an answer cites: "84" from "дыхание 84 в минуту" is not ЧСС.
var vitals = []struct{ label, said []string }{
	{[]string{"чсс", "пульс"}, []string{"серд", "пульс", "чсс", "удар"}},
	{[]string{"чдд", "дыхан"}, []string{"дыха", "дыш", "чдд"}},
	{[]string{"температур"}, []string{"темпер", "°"}},
}

var digitRe = regexp.MustCompile(`\d`)

// guardSlot keeps what of a slot's answer was said in what it cites, the card
// or the transcript; "" (a dash in the card) when nothing was. A ready choice
// ("да", "норма") needs only a citation: its word is the clinic's, not the
// doctor's.
func guardSlot(ev *evidence, all []Line, sl slot, answer string, sources []int) string {
	answer = strings.TrimSpace(answer)
	if cleanValue(answer) == "" {
		return ""
	}
	if counted(sources) {
		sources = nil
	}
	question := strings.ToLower(lastLine(sl.label))
	if digitRe.MatchString(answer) {
		for _, v := range vitals {
			if !containsAny(question, v.label) {
				continue
			}
			var cited strings.Builder
			for _, i := range sources {
				cited.WriteString(strings.ToLower(all[i].Text) + " ")
			}
			citedEv := newEvidence([]Line{{Text: cited.String()}})
			if !containsAny(cited.String(), v.said) || !citedEv.numbersHeard(answer) {
				slog.Warn("dropped template answer: a value cited from elsewhere", "question", question, "answer", answer)
				return ""
			}
		}
	}
	if isChoice(answer, question) {
		if len(sources) == 0 {
			slog.Warn("dropped template answer without sources", "question", question, "answer", answer)
			return ""
		}
		return answer
	}
	kept, _ := ev.check(answer, sources, true)
	if kept != answer {
		slog.Warn("dropped from template answer what was not said", "question", question, "answer", answer, "kept", kept)
	}
	return kept
}

func lastLine(s string) string {
	lines := sourceLines(s)
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// isChoice reports an answer that is one of the question's ready choices, or a
// plain yes or no, perhaps with a short detail after a comma.
func isChoice(answer, question string) bool {
	head := strings.ToLower(strings.TrimSpace(strings.SplitN(answer, ",", 2)[0]))
	switch head {
	case "да", "нет", "есть", "норма", "патология", "без патологии":
		return true
	}
	for _, m := range regexp.MustCompile(`[\p{L}-]+(?:\s*[/\\]\s*[\p{L}-]+)+`).FindAllString(question, -1) {
		for _, c := range regexp.MustCompile(`\s*[/\\]\s*`).Split(m, -1) {
			if head == strings.ToLower(c) {
				return true
			}
		}
	}
	return false
}
