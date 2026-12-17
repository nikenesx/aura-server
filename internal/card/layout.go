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
	"time"

	"github.com/nikenesx/aura-server/internal/llm"
)

// LayoutPromptVersion is part of the hash of a laid-out card: a new prompt
// makes the stored ones stale.
const LayoutPromptVersion = "template_v9"

// LayoutRequest is what a text is laid out from.
type LayoutRequest struct {
	// Kind is KindCard or KindRecommendations.
	Kind     string
	Template string
	Card     *Card
	// Lines are the transcript's phrases, for what the card left out.
	Lines []Line
	Roles map[string]string
}

// Hash identifies the template together with the card and the transcript it is
// filled from, so a stored result is used only while all are unchanged. The
// doctor's own final text is not part of it.
func (r LayoutRequest) Hash() string {
	var sections []SectionValue
	if r.Card != nil {
		sections = r.Card.Sections
	}
	// "None" is one thing, whether the worker or the API asks.
	lines, roles := append([]Line{}, r.Lines...), r.Roles
	if len(roles) == 0 {
		roles = nil
	}
	parts := []any{LayoutPromptVersion, r.Kind, r.Template, sections, lines, roles}
	if r.Kind == KindCard && r.Card != nil && len(r.Card.Doubts) > 0 {
		parts = append(parts, r.Card.Doubts) // only then: the texts stored before doubts stay good
	}
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ErrEmptyLayout means there is nothing to lay out.
var ErrEmptyLayout = errors.New("nothing to lay out")

// transcriptMax bounds the transcript shown beside the card, in characters: an
// hour-long appointment fits whole, and with the card and the answers it still
// fits --max-model-len.
const transcriptMax = 45000

// TranscriptPhrases reads the phrases of a stored transcript
// ({"phrases":[{"speaker","text"}]}) and its roles; nil when it cannot.
func TranscriptPhrases(transcript, roles json.RawMessage) ([]Line, map[string]string) {
	var tr struct {
		Phrases []Line `json:"phrases"`
	}
	if json.Unmarshal(transcript, &tr) != nil {
		return nil, nil
	}
	var byID map[string]string
	if len(roles) > 0 {
		_ = json.Unmarshal(roles, &byID)
	}
	return tr.Phrases, byID
}

// Layout lays the card out by the clinic's template, field by field. The
// template keeps its own words and order; each answer comes with the phrases
// it was said in. The model only picks: what it writes is checked against the
// card and the transcript, and what no field took is listed apart.
func (g *Generator) Layout(ctx context.Context, r LayoutRequest) (*Doc, error) {
	if strings.TrimSpace(r.Template) == "" || r.Card == nil {
		return nil, ErrEmptyLayout
	}
	slots, tail := parseTemplate(r.Template)
	facts := cardFacts(r.Card, newEvidence(r.Lines))
	if r.Kind == KindRecommendations {
		return g.layoutRecommendations(ctx, slots, tail, facts)
	}
	d, err := g.layoutCard(ctx, slots, tail, facts, r.Lines, r.Roles)
	if err != nil {
		return nil, err
	}
	d.addDoubts(r.Card)
	return d, nil
}

// slotMaxTokens leaves room for an answer in every slot of a batch.
const slotMaxTokens = 4096

const slotsPrompt = `Ты переносишь данные приёма в шаблон карты клиники. Карта — это только то, что прозвучало на приёме: без выводов и догадок.
На входе КАРТА приёма (строки [К1], [К2], …), РАСШИФРОВКА приёма (фразы [Р1], [Р2], …), если она есть, и список полей шаблона (номер, тип и вопрос). Для каждого поля верни объект {"n": номер поля, "answer": ответ, "card": номера строк карты, "phrases": номера фраз расшифровки}.

Правила:
1. answer — только сведения, которые прямо отвечают на вопрос поля. Никогда не повторяй в answer сам вопрос, номер поля или слова «поле», «абзац», «строка».
2. Каждый ответ обязан ссылаться на строки карты (card) и/или фразы расшифровки (phrases), где это сказано. Проверка сверяет слова ответа с ними: ответ без ссылки или со словами, которых там нет, заменяется на "—".
3. Перенеси в поле все строки карты, которые отвечают на его вопрос, целиком, через «; ». Если в карте для поля ничего нет, поищи в РАСШИФРОВКЕ: если врач прямо сказал (ЧСС, ЧДД, СНК, тургор, слизистые, лимфоузлы, кожа и шерсть, рефлексы, пальпация, аускультация и т. п.), возьми его слова. Слова владельца годятся только для жалоб, истории и анамнеза.
4. Ничего не выдумывай и не домысливай: ни дозировок, ни диагнозов, ни цифр. «Норма», «патология», «без патологии», «нет» — только если именно об этом так сказали. Если об этом не говорили, answer равен "—". Большинство полей шаблона обычно остаётся с "—": это правильно.
5. Показатель — только в своё поле: число дыханий не пиши в ЧСС, пульс не пиши в ЧДД. Если не сказано, к чему относится число, ставь "—".
6. Не путай время: «Лечение, проведённое ранее» и «препараты на постоянной основе» — то, что было до этого приёма; «Проведённые манипуляции на приёме» — что сделали на самом приёме (уколы, рентген, процедуры); назначения домой туда не пиши. Жалобы не пиши в поля о лечении.
7. Если у поля написано «бери только из: …», ссылайся только на эти строки карты (и на расшифровку, только если она там названа); других сведений для этого поля нет — тогда "—". Не переписывай в одно поле всю карту.
8. Пометки капсом в вопросе (например "НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ") — указания клиники врачу, а не данные: не пересказывай их. Пояснение после слова «подсказка» говорит, что писать в поле; его слова не данные.
9. Тип «строка» — короткий ответ в одну строку. Тип «абзац» — ответ из нескольких фактов через «; ».
10. Если в вопросе поля через «/» или «\\» перечислены готовые варианты (например «да/нет», «патология/норма»), answer — один из них, без повтора самих вариантов («да», «норма»); если об этом не говорили — "—". Короткую деталь можно добавить после варианта («да, один раз»).
11. Формулировки врача не переписывай: сохраняй его слова, цифры и единицы. Простой текст, без разметки.

Пример. Карта: «[К1] Жалобы: чешется ухо» и «[К2] Данные осмотра: дыхание 40 в минуту». Расшифровка: «[Р7] владелец: рвоты не было». Поле 1 (абзац): «Жалобы:», поле 2 (строка): «ЧСС:», поле 3 (строка): «Рвота: да/нет», поле 4 (строка): «Диарея: да/нет». Ответ: [{"n":1,"answer":"чешется ухо","card":[1],"phrases":[]},{"n":2,"answer":"—","card":[],"phrases":[]},{"n":3,"answer":"нет","card":[],"phrases":[7]},{"n":4,"answer":"—","card":[],"phrases":[]}].`

// numbered shows lines as "[К1] …" for the model to cite by number.
func numbered(prefix string, lines []string) string {
	var b strings.Builder
	for i, l := range lines {
		fmt.Fprintf(&b, "[%s%d] %s\n", prefix, i+1, l)
	}
	return strings.TrimSpace(b.String())
}

// slotAnswer is one field's answer with what it cites: indexes into the card's
// facts followed by the transcript's phrases.
type slotAnswer struct {
	text    string
	sources []int
}

// slotBatch is how many fields go to the model at once: a small model keeps
// every answer when it has a dozen to give, and loses the tail of forty.
const slotBatch = 12

// slotParallel is how many batches are asked side by side: a long template must
// not push every other appointment out of the model's queue.
const slotParallel = 6

// layoutInput is what the fields of one card are filled from: its facts, then
// the transcript, in one list the answers cite by position.
type layoutInput struct {
	facts []fact
	lines []Line
	all   []Line
	ev    *evidence
	// prompt is the part every batch shares. It goes first, so vLLM computes it
	// once for all of them.
	prompt string
}

func newLayoutInput(facts []fact, lines []Line, roles map[string]string) *layoutInput {
	in := &layoutInput{facts: facts, lines: lines}
	cardLines := make([]string, len(facts))
	for i, f := range facts {
		cardLines[i] = f.line()
		in.all = append(in.all, Line{Text: f.line()})
	}
	in.all = append(in.all, lines...)
	in.ev = newEvidence(in.all)
	in.prompt = "КАРТА:\n" + numbered("К", cardLines)
	var said []string
	size := 0
	for _, l := range lines {
		who := l.Speaker
		if title := roleTitles[roles[l.Speaker]]; title != "" {
			who = title
		}
		text := who + ": " + strings.Join(strings.Fields(l.Text), " ")
		if size += len([]rune(text)); size > transcriptMax {
			break
		}
		said = append(said, text)
	}
	if len(said) > 0 {
		in.prompt += "\n\nРАСШИФРОВКА:\n" + numbered("Р", said)
	}
	return in
}

// phrases turns what an answer cites into transcript phrases: a cited phrase is
// itself, a cited fact is the phrases it came from. Then they are narrowed to
// the ones that carry the answer, fact by fact.
func (in *layoutInput) phrases(answer string, cited []int, topic []string) []int {
	var from []int
	for _, i := range cited {
		if i < len(in.facts) {
			for _, s := range in.facts[i].sources {
				if !slices.Contains(from, s) {
					from = append(from, s)
				}
			}
		} else if at := i - len(in.facts); at < len(in.lines) && !slices.Contains(from, at) {
			from = append(from, at)
		}
	}
	slices.Sort(from)
	if len(from) == 0 {
		return []int{}
	}
	ev := newEvidence(in.lines)
	out := []int{}
	for _, part := range splitFacts(answer) {
		probe := part
		if isChoice(part, "") || len(stems(part)) == 0 {
			// "нет" has no words of its own to look for: the question's do.
			probe = part + " " + strings.Join(topic, "а ") + "а"
		}
		for _, s := range ev.locate(probe, from) {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	slices.Sort(out)
	return out
}

// layoutCard asks the model for the answer to every field, a few at a time, puts
// the facts no field took where they belong, and lists the ones left.
func (g *Generator) layoutCard(ctx context.Context, slots []slot, tail string, facts []fact, lines []Line, roles map[string]string) (*Doc, error) {
	in := newLayoutInput(facts, lines, roles)
	labels := make([]string, len(slots))
	rules := make([]*slotRule, len(slots))
	// Each rule sees only the lines it may cite; the rest are blanked so the
	// indexes still match.
	scoped := map[*slotRule]*evidence{nil: in.ev}
	for i, sl := range slots {
		labels[i] = sl.label
		r := ruleFor(sl.label)
		rules[i] = r
		if scoped[r] != nil {
			continue
		}
		seen := slices.Clone(in.all)
		for k := range seen {
			if !r.allows(k, in.facts) {
				seen[k].Text = ""
			}
		}
		scoped[r] = newEvidence(seen)
	}

	// What the card already says goes straight into its field; the model is
	// asked only about the fields the card has nothing for.
	answers := make([]slotAnswer, len(slots))
	var ask []int
	filled := map[*slotRule]bool{}
	for i, sl := range slots {
		// Of two fields of one rule the first takes the facts: the second is
		// asked something narrower, or the same again.
		if (len(choicesOf(lastLine(sl.label))) == 0 || !sl.line) && !filled[rules[i]] {
			answers[i].text, answers[i].sources = rules[i].fromFacts(facts)
			filled[rules[i]] = answers[i].text != ""
		}
		if answers[i].text == "" && (rules[i] == nil || !rules[i].rest) {
			ask = append(ask, i)
		}
	}
	errs := make([]error, (len(ask)+slotBatch-1)/slotBatch)
	limit := make(chan struct{}, slotParallel)
	var wg sync.WaitGroup
	for bi := range errs {
		batch := ask[bi*slotBatch : min((bi+1)*slotBatch, len(ask))]
		wg.Add(1)
		go func() {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			got, err := g.fillBatch(ctx, slots, rules, batch, in)
			if err != nil {
				errs[bi] = err
				return
			}
			for i, a := range got {
				at := batch[i]
				r := rules[at]
				text := r.guard(scoped[r], in, slots[at], cleanAnswer(a.text, labels), a.sources)
				answers[at] = slotAnswer{text, a.sources}
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	for i := range answers {
		for j := range answers[:i] {
			if rules[i] != nil && rules[i] == rules[j] && !isChoice(answers[i].text, "") && answers[i].text == answers[j].text {
				answers[i] = slotAnswer{}
			}
		}
		if answers[i].text != "" {
			answers[i].sources = in.phrases(answers[i].text, answers[i].sources, rules[i].topicOf(slots[i].label))
		} else {
			answers[i].sources = []int{}
		}
	}
	g.placeLeft(ctx, slots, rules, answers, in)

	d := buildDoc(slots, tail, answers)
	for i := range d.Blocks {
		if r := rules[i]; r != nil {
			d.Blocks[i].Key, d.Blocks[i].Fields = r.key, r.fields
		}
	}
	for _, f := range leftFacts(facts, answers) {
		d.Rest = append(d.Rest, Item{Text: f.line(), Sources: f.sources})
	}
	return d, nil
}

// buildDoc puts the answers into the template's fields.
func buildDoc(slots []slot, tail string, answers []slotAnswer) *Doc {
	d := &Doc{Blocks: make([]Block, len(slots)), Tail: tail}
	for i, sl := range slots {
		b := Block{Head: sl.head, Sep: sl.sep, Sources: []int{}, Line: sl.line, Optional: sl.optional}
		b.Value = strings.TrimSpace(answers[i].text)
		if sl.line {
			b.Value = strings.Join(strings.FieldsFunc(b.Value, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
		}
		if b.Value != "" {
			b.Sources = append(b.Sources, answers[i].sources...)
		} else if sl.ready != "" {
			b.Value, b.Origin = sl.ready, OriginTemplate
		}
		d.Blocks[i] = b
	}
	return d
}

// question is the field as the model is asked it.
func (s slot) question() string {
	q := "«" + strings.Join(strings.Fields(s.label), " ") + "»"
	if s.hint != "" {
		q += " (подсказка: " + strings.Join(strings.Fields(s.hint), " ") + ")"
	}
	return q
}

// fillBatch answers the fields of batch; the result is by position in it.
func (g *Generator) fillBatch(ctx context.Context, slots []slot, rules []*slotRule, batch []int, in *layoutInput) ([]slotAnswer, error) {
	var q strings.Builder
	for _, i := range batch {
		kind := "абзац"
		if slots[i].line {
			kind = "строка"
		}
		fmt.Fprintf(&q, "Поле %d (%s): %s", i+1, kind, slots[i].question())
		if r := rules[i]; r != nil {
			fmt.Fprintf(&q, " — бери только из: %s", fieldTitles(r, g.template))
		}
		q.WriteString("\n")
	}
	n := len(batch)
	numbers := func(last int) map[string]any {
		return map[string]any{"type": "array", "maxItems": maxSources,
			"items": map[string]any{"type": "integer", "minimum": 0, "maximum": last}}
	}
	// The order the model writes in: the answer first, then what it cites.
	var item orderedProps
	item.set("n", map[string]any{"type": "integer"})
	item.set("answer", map[string]any{"type": "string", "maxLength": maxValueChars})
	item.set("card", numbers(len(in.facts)))
	item.set("phrases", numbers(len(in.lines)))
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{"slots": map[string]any{
			"type": "array", "minItems": n, "maxItems": n,
			"items": map[string]any{
				"type": "object", "properties": item,
				"required": []string{"n", "answer", "card", "phrases"}, "additionalProperties": false,
			},
		}},
		"required":             []string{"slots"},
		"additionalProperties": false,
	}
	messages := []llm.Message{
		{Role: "system", Content: slotsPrompt},
		{Role: "user", Content: in.prompt + "\n\nПОЛЯ ШАБЛОНА:\n" + q.String()},
	}
	sampling := llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: slotMaxTokens}
	started := time.Now()
	defer func() {
		slog.Debug("layout request", "fields", n, "took", time.Since(started).Round(100*time.Millisecond))
	}()
	ask := func(s llm.Sampling) (json.RawMessage, error) {
		return g.call(ctx, func() (json.RawMessage, error) {
			return g.model.JSONStream(ctx, messages, "card_slots", schema, s, nil)
		})
	}
	raw, err := ask(sampling)
	if errors.Is(err, llm.ErrCut) {
		sampling.RepetitionPenalty = cutRetry.RepetitionPenalty
		raw, err = ask(sampling)
	}
	if err != nil {
		return nil, err
	}
	var out struct {
		Slots []struct {
			N      json.Number `json:"n"`
			Answer string      `json:"answer"`
			// Numbers, not ints: a model that loops writes one 300 digits long,
			// and that must cost a citation, not the whole card.
			Card    []json.Number `json:"card"`
			Phrases []json.Number `json:"phrases"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode template slots: %w", err)
	}
	answers := make([]slotAnswer, n)
	for i, a := range out.Slots {
		k := slices.Index(batch, atoi(a.N)-1)
		if k < 0 {
			k = i // a wrong number: the position is the better guess
		}
		if k >= n {
			continue
		}
		var src []int
		for _, v := range a.Card {
			if c := atoi(v); c >= 1 && c <= len(in.facts) {
				src = append(src, c-1)
			}
		}
		for _, v := range a.Phrases {
			if p := atoi(v); p >= 1 && p <= len(in.lines) {
				src = append(src, len(in.facts)+p-1)
			}
		}
		answers[k] = slotAnswer{text: a.Answer, sources: src}
	}
	return answers, nil
}

// atoi is a number the model wrote, -1 when it is not one.
func atoi(n json.Number) int {
	v, err := n.Int64()
	if err != nil {
		return -1
	}
	return int(v)
}

// headerFields are the patient's own data: they are on the screen and in the
// clinic's record anyway, so a template without them loses nothing.
var headerFields = []string{"owner_name", "pet_name", "species", "age", "sex", "breed"}

// leftFacts are the facts whose words are in none of the answers. The header
// and what goes to the owner are not counted: they have their own place.
func leftFacts(facts []fact, answers []slotAnswer) []fact {
	taken := map[string]bool{}
	var b strings.Builder
	for _, a := range answers {
		for _, w := range words(a.text) {
			taken[string(w)] = true
		}
		b.WriteString(strings.ToLower(a.text) + "\n")
	}
	var out []fact
	for _, f := range facts {
		if slices.Contains(headerFields, f.key) || f.key == "recommendations" {
			continue
		}
		hit, all := 0, 0
		for _, w := range words(f.text) {
			if len(w) < 3 && !digitsRe.MatchString(string(w)) {
				continue
			}
			all++
			if taken[string(w)] {
				hit++
			}
		}
		if all == 0 || 4*hit >= 3*all || strings.Contains(b.String(), strings.ToLower(f.text)) {
			continue
		}
		out = append(out, f)
	}
	return out
}

const assignPrompt = `Ты раскладываешь готовые записи ветеринарного приёма по полям шаблона клиники. Записи не переписывай: для каждой только выбери номер поля, к вопросу которого она относится по смыслу. Если ни одно поле не подходит, выбери 0. Не выбирай поле «примерно о том же»: неверное поле хуже, чем 0.
Ответ — объект, где ключ — номер записи, значение — номер поля.`

// assign asks the model which field each fact belongs to. may lists the fields
// a fact may go to; a fact with none is not asked about. The answer is by fact,
// -1 for none.
func (g *Generator) assign(ctx context.Context, prompt string, slots []slot, facts []fact, may func(f, s int) bool) ([]int, error) {
	out := make([]int, len(facts))
	var props orderedProps
	var required []string
	var b strings.Builder
	asked := map[int]bool{}
	for fi, f := range facts {
		out[fi] = -1
		allowed := []int{0}
		for si := range slots {
			if may(fi, si) {
				allowed = append(allowed, si+1)
				asked[si] = true
			}
		}
		if len(allowed) == 1 {
			continue
		}
		key := itoa(fi + 1)
		props.set(key, map[string]any{"type": "integer", "enum": allowed})
		required = append(required, key)
		fmt.Fprintf(&b, "%s. %s\n", key, f.line())
	}
	if len(required) == 0 {
		return out, nil
	}
	var q strings.Builder
	for si, sl := range slots {
		if asked[si] {
			fmt.Fprintf(&q, "Поле %d: %s\n", si+1, sl.question())
		}
	}
	schema := map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	messages := []llm.Message{
		{Role: "system", Content: prompt},
		{Role: "user", Content: "ПОЛЯ ШАБЛОНА:\n" + q.String() + "\nЗАПИСИ:\n" + b.String()},
	}
	raw, err := g.call(ctx, func() (json.RawMessage, error) {
		return g.model.JSONStream(ctx, messages, "fact_fields", schema,
			llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: 1024}, nil)
	})
	if err != nil {
		return nil, err
	}
	var got map[string]int
	if err := json.Unmarshal(raw, &got); err != nil {
		return nil, fmt.Errorf("decode fact fields: %w", err)
	}
	for fi := range facts {
		if si := got[itoa(fi+1)] - 1; si >= 0 && si < len(slots) && may(fi, si) {
			out[fi] = si
		}
	}
	return out, nil
}

// maxAssigned bounds how many facts one question is about.
const maxAssigned = 60

// placeLeft gives the facts no answer took a second chance: the model names the
// field, and the fact goes there word for word. Failing costs nothing: the
// facts are then listed as left.
func (g *Generator) placeLeft(ctx context.Context, slots []slot, rules []*slotRule, answers []slotAnswer, in *layoutInput) {
	left := leftFacts(in.facts, answers)
	if len(left) == 0 {
		return
	}
	left = left[:min(len(left), maxAssigned)]
	to, err := g.assign(ctx, assignPrompt, slots, left, func(f, s int) bool {
		if r := rules[s]; r != nil && r.rest {
			return false // filled last, with what is left even then
		}
		if len(choicesOf(lastLine(slots[s].label))) > 0 && slots[s].line {
			return false // "да/нет" takes a word, not a fact
		}
		return rules[s].takes(slots[s].label, left[f])
	})
	if err != nil {
		slog.Warn("facts left out of the template were not placed", "facts", len(left), "error", err)
		to = slices.Repeat([]int{-1}, len(left))
	}
	for fi, si := range to {
		if si < 0 {
			si = slices.IndexFunc(rules, func(r *slotRule) bool { return r != nil && r.rest && slices.Contains(r.fields, left[fi].key) })
		}
		if si < 0 {
			continue
		}
		a := &answers[si]
		if a.text != "" && !strings.Contains(strings.ToLower(left[fi].text), strings.ToLower(a.text)) {
			a.text = strings.TrimRight(a.text, ". ;") + "; " + left[fi].text
		} else {
			a.text = left[fi].text
		}
		for _, s := range left[fi].sources {
			if !slices.Contains(a.sources, s) {
				a.sources = append(a.sources, s)
			}
		}
		slices.Sort(a.sources)
	}
}

const recommendationsPrompt = `Ты раскладываешь готовые записи ветеринарного приёма по полям памятки для владельца животного. Записи не переписывай: для каждой только выбери номер поля, к которому она относится по смыслу: кормление и лакомства — в поле о диете; лекарства, капли, мази, антибиотики, добавки — в поле о препаратах; уход, обработки, ограничения — в поле об уходе; анализы и снимки — в поле об исследованиях; когда прийти снова — в поле о повторном приёме. Если подходящего поля нет, выбери 0: неверное поле хуже, чем 0.
Ответ — объект, где ключ — номер записи, значение — номер поля.`

// otherRecommendations is printed over what the clinic's template has no field
// for: a prescription must reach the owner whatever the template asks about.
const otherRecommendations = "Другие рекомендации:"

// layoutRecommendations sorts the card's prescriptions into the template's
// fields. The model only chooses the field, so a prescription cannot be lost,
// reworded or made up on the way.
func (g *Generator) layoutRecommendations(ctx context.Context, slots []slot, tail string, facts []fact) (*Doc, error) {
	to, err := g.assign(ctx, recommendationsPrompt, slots, facts, func(f, s int) bool {
		return recommendationTakes(slots[s].label, facts[f])
	})
	if err != nil {
		return nil, err
	}
	for fi, f := range facts {
		if f.key != "recommendations" {
			continue
		}
		// A medicine goes to the field for medicines whatever the model thinks.
		if at := slices.IndexFunc(slots, func(s slot) bool { return isDrugField(s.label) }); at >= 0 &&
			hasStem(f.text, drugStems) && !hasStem(f.text, examStems) {
			to[fi] = at
		}
	}
	placed := make([][]Item, len(slots)+1)
	keys := make([]string, len(slots))
	for fi, f := range facts {
		si := to[fi]
		if si < 0 {
			if f.key != "recommendations" && f.key != "tests" {
				continue
			}
			si = len(slots)
		} else if keys[si] == "" || f.key == "recommendations" {
			keys[si] = f.key
		}
		placed[si] = append(placed[si], Item{Text: f.text, Sources: f.sources})
	}
	answers := make([]slotAnswer, len(slots))
	for i, items := range placed[:len(slots)] {
		if len(items) > 0 {
			answers[i].text, answers[i].sources = itemsValue(items)
		}
	}
	d := buildDoc(slots, tail, answers)
	for i := range d.Blocks {
		b := &d.Blocks[i]
		if len(placed[i]) > 1 && !b.Line && b.Sep != "" {
			b.Sep = strings.TrimRight(b.Sep, " ") + "\n"
		}
		if b.Key = keys[i]; b.Key == "" && recommendationHeader(slots[i].label) == "" {
			b.Key = "recommendations"
		}
		if b.Key != "" {
			b.Fields = []string{b.Key}
		}
	}
	if other := placed[len(slots)]; len(other) > 0 {
		b := Block{Head: d.Tail + "\n\n" + otherRecommendations, Sep: "\n", Key: "recommendations", Fields: []string{"recommendations"}}
		b.Value, b.Sources = itemsValue(other)
		d.Blocks, d.Tail = append(d.Blocks, b), ""
	}
	return d, nil
}

// recommendationHeader is the card field a question of a recommendations
// template asks for by name; "" when it asks for something to do.
func recommendationHeader(label string) string {
	q := strings.ToLower(lastLine(label))
	for _, h := range []struct {
		asked []string
		key   string
	}{
		{[]string{"владел", "ф.и.о", "фио"}, "owner_name"},
		{[]string{"кличк", "питомец", "имя животн"}, "pet_name"},
		{[]string{"вид животн"}, "species"},
		{[]string{"пород"}, "breed"},
		{[]string{"возраст"}, "age"},
		{[]string{"температур"}, "temperature"},
		{[]string{"вес животн", "масса", "вес:"}, "weight"},
		{[]string{"диф"}, "differential_diagnosis"},
		{[]string{"диагноз"}, "diagnosis"},
		{[]string{"прогноз"}, "prognosis"},
		{[]string{"жалоб"}, "complaints"},
	} {
		if containsAny(q, h.asked) {
			return h.key
		}
	}
	return ""
}

// recommendationTakes says whether a fact may go to a field of a
// recommendations template: the patient's data and the diagnosis only where
// they are asked for, what to do anywhere else.
func recommendationTakes(label string, f fact) bool {
	if key := recommendationHeader(label); key != "" {
		return f.key == key
	}
	if f.key != "recommendations" && f.key != "tests" {
		return false
	}
	q := strings.ToLower(lastLine(label))
	switch {
	case containsAny(q, []string{"диет", "питани", "корм", "рацион"}):
		return hasStem(f.text, foodStems)
	case isDrugField(label):
		return f.key != "tests" && !hasStem(f.text, examStems) && (hasStem(f.text, drugStems) || !hasStem(f.text, careStems))
	}
	return true
}

func isDrugField(label string) bool {
	return recommendationHeader(label) == "" &&
		containsAny(strings.ToLower(lastLine(label)), []string{"препарат", "лекарств", "медикамент"})
}

var (
	foodStems = []string{"корм", "диет", "пита", "пищ", "лакомств", "рацион", "вода", "воды", "воду", "стола", "ед", "куша", "мяс", "натурал", "голод", "добавк", "вкусняш"}
	drugStems = []string{"антибиот", "препарат", "мг", "мл", "таблет", "табл", "капл", "капсул", "мазь", "мази", "гель", "гели", "укол", "инъекц", "обезбол", "противовоспал", "антигистам", "витамин", "суспенз", "сироп", "спрей", "раствор", "свеч"}
	// examStems and careStems are what a visit prescribes that is not a medicine.
	examStems = []string{"рентген", "узи", "скрининг", "анализ", "обследован", "консультац"}
	careStems = []string{"операц", "воротник", "попон", "снятие", "прием", "осмотр", "щетк", "ультразвук", "стоимост", "разлизыв", "разгрыз", "вскрыт", "удален"}
)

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

// vitals are the template's fields for a measured value, with the words that
// must be in what an answer cites: "84" from "дыхание 84 в минуту" is not ЧСС.
var vitals = []struct{ label, said []string }{
	{[]string{"чсс", "пульс"}, []string{"серд", "пульс", "чсс", "удар"}},
	{[]string{"чдд", "дыхан"}, []string{"дыха", "дыш", "чдд"}},
	{[]string{"температур"}, []string{"темпер", "°"}},
}

var digitRe = regexp.MustCompile(`\d`)

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(s[strings.LastIndex(s, "\n")+1:])
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

var (
	choiceRunRe = regexp.MustCompile(`[\p{L}-]+(?:\s*[/\\]\s*[\p{L}-]+)+`)
	choiceSepRe = regexp.MustCompile(`\s*[/\\]\s*`)
)

// choicesOf are the ready answers a question prints: "да/нет".
func choicesOf(question string) []string {
	var out []string
	for _, m := range choiceRunRe.FindAllString(strings.ToLower(question), -1) {
		out = append(out, choiceSepRe.Split(m, -1)...)
	}
	return out
}

// isChoice reports an answer that is one of the question's ready choices, or a
// plain yes or no, perhaps with a short detail after a comma.
func isChoice(answer, question string) bool {
	head := strings.ToLower(strings.TrimSpace(strings.SplitN(answer, ",", 2)[0]))
	switch head {
	case "да", "нет", "есть", "норма", "патология", "без патологии":
		return true
	}
	return slices.Contains(choicesOf(question), head)
}
