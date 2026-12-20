package card

import (
	"context"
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

// A long appointment is read in parts. Asked for the whole card at once, the
// model keeps the opening and the last topics, loses the middle, loops, and
// writes down the other animals the doctor tells of. So:
//
//  1. every part gives its facts, each with its phrases, all parts at once;
//  2. at the same time the long phrases are marked: about this patient, an
//     example from practice, or talk that is not the appointment;
//  3. code drops the facts that came from examples and talk, and what the
//     phrases do not say;
//  4. the model says which facts repeat each other, and the prescriptions told
//     in several places are put together.
//
// The model never rewrites the whole card, so a fact found is not lost later.

const (
	// partChars and partPhrases bound a part: small enough that nothing in it
	// is skipped, large enough to understand it.
	partChars   = 3000
	partPhrases = 45
	// partTail is the fewest phrases worth a part of their own.
	partTail = 8
	// partLead is how many phrases before a part are shown for context.
	partLead = 6
	// partFacts and factChars cap what one part gives; a loop stops there.
	partFacts = 24
	factChars = 280
	// partMaxTokens is above any sound reply of a part: a longer one is a loop,
	// and the sooner it is cut and asked again, the sooner the card is ready.
	partMaxTokens = 1600
	// partParallel is how many requests of one card run at once: no more than
	// laying a card out asks (slotParallel), so a card never puts more load on the
	// model server than the appointments of a usual day.
	partParallel = slotParallel

	markWindow = 70
	markLead   = 25
	// markChars is the shortest phrase worth marking: "Угу" says nothing.
	markChars = 45
)

// What a fact or a phrase is about.
const (
	aboutPatient = "patient"
	aboutExample = "example"
	aboutOutside = "outside"
)

var aboutNames = []string{aboutPatient, aboutExample, aboutOutside}

// found is one fact of a part.
type found struct {
	About   string `json:"about"`
	Field   string `json:"field"`
	Text    string `json:"text"`
	Sources []int  `json:"sources"`
}

// span is the phrases [from, to).
type span struct{ from, to int }

// partsOf splits the transcript into parts.
func partsOf(lines []Line) []span {
	var out []span
	from, size := 0, 0
	for i, l := range lines {
		n := len([]rune(l.Text)) + 15
		if i > from && (size+n > partChars || i-from >= partPhrases) {
			out = append(out, span{from, i})
			from, size = i, 0
		}
		size += n
	}
	out = append(out, span{from, len(lines)})
	if n := len(out); n > 1 && out[n-1].to-out[n-1].from < partTail {
		out[n-2].to = out[n-1].to
		out = out[:n-1]
	}
	return out
}

// partHints say what goes into a field, for a model that sees only a part.
var partHints = map[string]string{
	"complaints":             "с чем пришёл владелец, что его беспокоит сейчас",
	"anamnesis":              "что было до приёма и как живёт животное: развитие симптомов, аппетит, питание, содержание, стул и мочеиспускание, кастрация, прививки, обработки от паразитов, перенесённые болезни и операции, прежнее лечение, препараты, которые уже получает",
	"examination":            "что врач увидел, нащупал, измерил у этого животного сегодня, и результаты уже сделанных исследований (УЗИ, рентген, анализы, скрининг)",
	"weight":                 "измеренный сегодня, числом с единицей",
	"temperature":            "измеренная сегодня",
	"diagnosis":              "болезнь, которую врач назвал у этого животного, в том числе когда диктует заключение вслух",
	"differential_diagnosis": "болезнь, которую врач назвал как возможную у этого животного или хочет исключить",
	"prognosis":              "что врач сказал о вероятном исходе у этого животного",
	"tests":                  "исследования, которые врач советует сделать или сделал сегодня: анализы, рентген, УЗИ, скрининг, консультация другого врача",
	"recommendations":        "назначение или указание врача владельцу: препарат с дозой, кратностью и сроком; уход, кормление, обработки, операция, повторный приём; каждое отдельно",
}

const partPrompt = `Ты помогаешь ветеринарному врачу вести карту приёма. Перед тобой часть автоматической расшифровки разговора врача с владельцем. Выпиши из неё факты для тех полей карты, которые названы в задании в конце.

Каждый факт — объект:
- about — о ком он: "patient" — о животном, которое сейчас на приёме; "example" — о другом животном, о людях или общее объяснение (случаи из практики, снимки других животных, «бывает», «у других котов», как устроена болезнь вообще, как обычно проходит операция); "outside" — разговор не о приёме (цены, запись, оплата, личное, другой пациент, коллеги);
- field — поле из задания;
- text — сам факт, коротко, словами врача и владельца; он должен быть понятен без остального разговора: вместо «его», «это», «там» назови, о чём речь;
- sources — номера фраз, где это сказано (от одной до четырёх).

Правила:
1. Только то, что сказано в этой части. Ничего не добавляй: ни препаратов, ни доз, ни диагнозов, ни «нормы». Если о чём-то не говорили, факта нет: не пиши «не указано», «не назначено», «не сделано». Если для полей задания ничего не сказано, верни пустой список.
2. Один факт — одна мысль, одна короткая фраза. Разное пиши отдельными фактами, один и тот же факт не повторяй.
3. Ответ владельца на вопрос врача — тоже факт: «Рвота была? — Нет» → «рвоты не было».
4. Назначение пиши целиком в одном факте: препарат, доза, как давать, сколько раз, сколько дней — всё, что врач о нём сказал в этой части. Чего он не сказал, того не пиши.
5. Врач часто диктует заключение вслух отдельными словами («так, дальше гингивит»): это диагнозы и назначения, не пропусти ни одного.
6. Если врач предложил и сам отменил («это лучше не надо, уберу»), назначения нет.
7. Расшифровка сделана автоматически, слова бывают искажены: пиши термин правильно, если он ясно узнаётся («Донталитиас» — одонтолитиаз, «ПАШ слюны» — pH слюны). Непонятное название не угадывай: пиши, как в расшифровке.
8. Вопросы врача без ответа, приветствия и болтовню не выписывай.`

// planFields are asked for by a request of their own: in one request with the
// history the model gets to the prescriptions tired. Both requests share all
// but the task at their end, so the part is read once.
var planFields = []string{"diagnosis", "differential_diagnosis", "prognosis", "tests", "recommendations"}

// partTask is one request over a part: the names the model picks from, and the
// card field behind each.
type partTask struct {
	names  []string
	fields map[string]string
	hints  string
}

func (t *partTask) add(name, field, hint string) {
	if t.fields == nil {
		t.fields = map[string]string{}
	}
	t.names = append(t.names, name)
	t.fields[name] = field
	if hint != "" {
		hint = ": " + hint
	}
	t.hints += "- " + name + hint + "\n"
}

// partTasks are the two requests a part is read with. The header is asked for
// only when the clinic's record does not have it.
func (g *Generator) partTasks(patient *Patient) []partTask {
	known := map[string]bool{}
	if patient != nil {
		for key, v := range map[string]string{"owner_name": patient.OwnerName, "pet_name": patient.Name,
			"species": patient.Species, "breed": patient.Breed, "sex": patient.Sex, "age": patient.Birthday} {
			known[key] = v != "" && (key != "sex" || SexTitle(v) != "")
		}
	}
	var history, plan partTask
	for _, s := range g.template.Sections {
		for _, f := range s.Fields {
			switch {
			case known[f.Key]:
			case slices.Contains(planFields, f.Key):
				plan.add(strings.ToLower(f.Title), f.Key, partHints[f.Key])
			default:
				hint := f.Hint
				if h := partHints[f.Key]; h != "" {
					hint = h
				}
				history.add(strings.ToLower(f.Title), f.Key, hint)
			}
		}
	}
	return []partTask{history, plan}
}

const markPrompt = `Перед тобой часть расшифровки ветеринарного приёма: номера фраз в квадратных скобках. На приёме одно животное — пациент. Для каждой фразы из списка выбери, о ком она:
- "patient" — об этом пациенте: расспрос и ответы владельца, осмотр, что врач у него видит, его диагноз, анализы и назначения ему, объяснение, что с ним;
- "example" — врач показывает снимки или рассказывает случаи других животных («могу показать, как это выглядит», «вот у таксы», «бывают такие ситуации», «бывает, что», «был случай»), или объясняет, как вообще устроена болезнь, операция, наркоз;
- "outside" — не о приёме: личное, работа, коллеги, другой пациент, цены, запись и оплата.
Рассказ о чужих случаях обычно длится много фраз подряд и кончается, когда врач возвращается к пациенту («что касается его», «у него», «так, сейчас запишем»).
Ответ — объект: номер фразы и выбранное слово.`

func spokenLines(lines []Line, roles map[string]string, from, to int) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		who := lines[i].Speaker
		if t := roleTitles[roles[who]]; t != "" {
			who = t
		}
		fmt.Fprintf(&b, "[%d] %s: %s\n", i, who, strings.Join(strings.Fields(lines[i].Text), " "))
	}
	return b.String()
}

// factsOf asks for the facts of one part.
func (g *Generator) factsOf(ctx context.Context, lines []Line, roles map[string]string, patient *Patient, task partTask, p span) ([]found, error) {
	var user strings.Builder
	user.WriteString(patientPrompt(patient))
	if patient != nil {
		user.WriteString(historyPrompt(patient.History.before(patient.At)))
	}
	if p.from > 0 {
		user.WriteString("Что было перед этой частью (только для понимания, фактов отсюда не выписывай):\n")
		user.WriteString(spokenLines(lines, roles, max(0, p.from-partLead), p.from) + "\n")
	}
	user.WriteString("Часть расшифровки. Формат строки: [номер фразы] говорящий: текст.\n\n")
	user.WriteString(spokenLines(lines, roles, p.from, p.to))
	user.WriteString("\nЗАДАНИЕ. Выпиши факты для этих полей:\n" + task.hints)

	var item orderedProps
	item.set("about", map[string]any{"type": "string", "enum": aboutNames})
	item.set("field", map[string]any{"type": "string", "enum": task.names})
	item.set("text", map[string]any{"type": "string", "maxLength": factChars})
	item.set("sources", map[string]any{"type": "array", "minItems": 1, "maxItems": 4,
		"items": map[string]any{"type": "integer", "minimum": p.from, "maximum": p.to - 1}})
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{"facts": map[string]any{"type": "array", "maxItems": partFacts, "items": map[string]any{
			"type": "object", "properties": item, "required": []string{"about", "field", "text", "sources"}, "additionalProperties": false,
		}}},
		"required": []string{"facts"}, "additionalProperties": false,
	}
	var reply struct {
		Facts []found `json:"facts"`
	}
	err := g.ask(ctx, "part_facts", partPrompt, user.String(), schema, partMaxTokens, &reply)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []found
	for _, f := range reply.Facts {
		if f.Field = task.fields[f.Field]; f.Field == "" {
			continue
		}
		f.Text = cleanValue(f.Text)
		f.Sources = cleanSources(f.Sources, len(lines))
		if len([]rune(f.Text)) >= factChars { // cut short by the limit: end it at a clause
			if at := strings.LastIndexAny(f.Text, ",;."); at > 0 {
				f.Text = f.Text[:at]
			}
		}
		key := f.Field + strings.ToLower(f.Text)
		if f.Text == "" || seen[key] {
			continue
		}
		seen[key] = true
		if f.Field == "recommendations" {
			// Two prescriptions in one fact; what belongs together is joined later.
			for _, t := range splitFacts(f.Text) {
				one := f
				one.Text = t
				out = append(out, one)
			}
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// ask makes one short greedy request and reads the reply into out. A reply cut
// by a loop is asked for again with a repetition penalty.
func (g *Generator) ask(ctx context.Context, name, system, user string, schema any, maxTokens int, out any) error {
	started := time.Now()
	defer func() {
		slog.Debug("card request", "name", name, "took", time.Since(started).Round(100*time.Millisecond))
	}()
	messages := []llm.Message{{Role: "system", Content: system}, {Role: "user", Content: user}}
	sampling := llm.Sampling{Temperature: 0, TopP: 1, TopK: 1, MaxTokens: maxTokens}
	try := func() (json.RawMessage, error) {
		return g.call(ctx, func() (json.RawMessage, error) {
			return g.model.JSONStream(ctx, messages, name, schema, sampling, nil)
		})
	}
	raw, err := try()
	if errors.Is(err, llm.ErrCut) {
		sampling.RepetitionPenalty = cutRetry.RepetitionPenalty
		raw, err = try()
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return nil
}

// marksOf asks what the long phrases of [p.from, p.to) are about.
func (g *Generator) marksOf(ctx context.Context, lines []Line, roles map[string]string, patient *Patient, p span) (map[int]string, error) {
	var props orderedProps
	var required []string
	for i := p.from; i < p.to; i++ {
		if len([]rune(lines[i].Text)) >= markChars {
			props.set(itoa(i), map[string]any{"type": "string", "enum": aboutNames})
			required = append(required, itoa(i))
		}
	}
	if len(required) == 0 {
		return nil, nil
	}
	schema := map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	var got map[string]string
	err := g.ask(ctx, "phrase_marks", markPrompt, patientPrompt(patient)+
		spokenLines(lines, roles, max(0, p.from-markLead), p.to)+"\nНомера фраз: "+strings.Join(required, ", "), schema, 1500, &got)
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	for i := p.from; i < p.to; i++ {
		if m := got[itoa(i)]; m != "" {
			out[i] = m
		}
	}
	return out, nil
}

// exampleRe is how a doctor tells of other animals. One such phrase says little
// ("рвота бывает?"); exampleRun of them close together are a doctor leafing
// through pictures of other patients.
var exampleRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:быва(?:ет|ют|ло|ли)|допустим|был случай|показать,? как)(?:[^\p{L}]|$)`)

const (
	exampleRun = 4
	exampleGap = 5
)

// exampleStretches marks the runs of such phrases. The first phrase of a run
// may still be about the patient, and is left as it is.
func exampleStretches(lines []Line, marks map[int]string) {
	first, last, n := -1, -1, 0
	flush := func() {
		if n >= exampleRun {
			for i := first + 1; i <= last; i++ {
				marks[i] = aboutExample
			}
		}
	}
	for i, l := range lines {
		if !exampleRe.MatchString(l.Text) {
			continue
		}
		if last < 0 || i-last > exampleGap {
			flush()
			first, n = i, 0
		}
		last = i
		n++
	}
	flush()
}

// gather reads the transcript in parts. Facts come in the order they were said.
func (g *Generator) gather(ctx context.Context, lines []Line, roles map[string]string, patient *Patient, progress func(float64)) ([]found, map[int]string, error) {
	parts := partsOf(lines)
	tasks := g.partTasks(patient)
	facts := make([][]found, len(parts)*len(tasks))
	errs := make([]error, len(facts))
	marks := map[int]string{}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	var wg sync.WaitGroup
	limit := make(chan struct{}, partParallel)
	run := func(do func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			do()
		}()
	}
	done := 0
	for i := range facts {
		p, task := parts[i/len(tasks)], tasks[i%len(tasks)]
		run(func() {
			if facts[i], errs[i] = g.factsOf(ctx, lines, roles, patient, task, p); errs[i] != nil {
				cancel() // the card cannot be put together without a part
			}
			mu.Lock()
			defer mu.Unlock()
			done++
			if progress != nil {
				progress(float64(done) / float64(len(facts)))
			}
		})
	}
	for from := 0; from < len(lines); from += markWindow {
		p := span{from, min(from+markWindow, len(lines))}
		run(func() {
			got, err := g.marksOf(ctx, lines, roles, patient, p)
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("phrases were not marked", "from", p.from, "to", p.to, "error", err)
				}
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for k, v := range got {
				marks[k] = v
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return nil, nil, err
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	exampleStretches(lines, marks)
	return slices.Concat(facts...), marks, nil
}

// emptyFactRe is a "fact" that only says there is none.
var emptyFactRe = regexp.MustCompile(`(?i)(?:не|нет)\s+(?:указ|уточн|озвуч|уточн|упомин|назначен|назначал|назван|измерен|измерял|проводил|сделан|определ)|^(?:жалоб нет|нет жалоб|жалоб не)`)

// verdict of a fact by where it was said.
type verdict int

const (
	takeFact verdict = iota
	doubtFact
	dropFact
)

// judge decides by what the phrases behind a fact are about and by whether
// another reading confirmed it. What to do is not thrown away on one mark: the
// doctor names the price of an analysis, or tells how such operations go, and
// means this patient too.
func judge(f found, marks map[int]string, confirmed string) verdict {
	away, example := 0, 0
	for _, s := range f.Sources {
		switch marks[s] {
		case aboutExample:
			away++
			example++
		case aboutOutside:
			away++
		}
	}
	marked := 2*away > len(f.Sources)
	mine := f.About == aboutPatient
	if !slices.Contains(planFields, f.Field) {
		if marked || !mine || confirmed == confirmNo {
			return dropFact
		}
		return takeFact
	}
	todo := f.Field == "recommendations" || f.Field == "tests"
	switch {
	case confirmed == confirmPast:
		return dropFact
	case !marked && (mine || todo):
		if confirmed == confirmNo {
			return doubtFact
		}
		return takeFact
	case marked && mine && todo && confirmed != confirmNo:
		if f.Field == "tests" || 2*example <= len(f.Sources) {
			return takeFact
		}
		return doubtFact
	}
	return dropFact
}
