package card

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/nikenesx/aura-server/internal/llm"
)

// layoutModel answers the questions of a layout: fields by a piece of their
// question, facts by a piece of the fact (the piece of the question it goes
// to). What is not listed gets "—", or 0.
type layoutModel struct {
	mu     sync.Mutex
	slots  map[string]string // question piece -> `"answer":…,"card":…,"phrases":…`
	assign map[string]string // fact piece -> question piece
	err    error
	asks   []string // the user message of each call
	sizes  []int    // fields per batch
}

var askedField = regexp.MustCompile(`(?m)^Поле (\d+)[^\n]*`)

func (m *layoutModel) JSONStream(_ context.Context, messages []llm.Message, name string, schema any, _ llm.Sampling, _ func(int)) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	user := messages[1].Content
	m.asks = append(m.asks, user)
	fields := askedField.FindAllStringSubmatch(user, -1)
	if name == "fact_fields" {
		got := map[string]int{}
		_, facts, _ := strings.Cut(user, "ЗАПИСИ:\n")
		for _, line := range strings.Split(strings.TrimSpace(facts), "\n") {
			n, text, _ := strings.Cut(line, ". ")
			got[n] = 0
			for piece, question := range m.assign {
				for _, f := range fields {
					if strings.Contains(text, piece) && strings.Contains(f[0], question) {
						got[n], _ = strconv.Atoi(f[1])
					}
				}
			}
		}
		return json.Marshal(got)
	}
	m.sizes = append(m.sizes, len(fields))
	var items []string
	for _, f := range fields {
		body := `"answer":"—","card":[],"phrases":[]`
		for piece, a := range m.slots {
			if strings.Contains(f[0], piece) {
				body = a
			}
		}
		items = append(items, `{"n":`+f[1]+`,`+body+`}`)
	}
	return json.RawMessage(`{"slots":[` + strings.Join(items, ",") + `]}`), nil
}

func said(answer, card, phrases string) string {
	return fmt.Sprintf(`"answer":%q,"card":[%s],"phrases":[%s]`, answer, card, phrases)
}

// testCard is a card with the given fields: a value, or items for a list.
func testCard(fields ...FieldValue) *Card {
	return &Card{Template: VetAppointment.ID, Sections: []SectionValue{{Fields: fields}}}
}

func val(key, title, value string, sources ...int) FieldValue {
	return FieldValue{Key: key, Title: title, Value: &value, Sources: sources}
}

func list(key, title string, items ...Item) FieldValue {
	return FieldValue{Key: key, Title: title, List: true, Items: items}
}

func layOutCard(t *testing.T, m *layoutModel, tpl string, c *Card, lines ...string) *Doc {
	t.Helper()
	r := LayoutRequest{Kind: KindCard, Template: tpl, Card: c}
	for _, l := range lines {
		r.Lines = append(r.Lines, Line{Speaker: "s0", Text: l})
	}
	d, err := NewGenerator(m, VetAppointment).Layout(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func wantText(t *testing.T, d *Doc, want string) {
	t.Helper()
	if got := d.Text(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

const clinicTemplate = `На что жалуется хозяин животного сейчас:
{{{textarea}}}
Сколько времени назад заметил:
{{{textarea}}}
Дегельминтизация (дата, препарат): НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ!!!!
{{{textarea}}}
АНАМНЕЗ БОЛЕЗНИ

ФИЗИКАЛЬНЫЙ ОСМОТР:

Ринит: {{{textfield}}}

Конъюнктивит: {{{TextField}}}

Аускультация ДС: верхний отдел патология\норма {{{ textfield }}}

нижний отдел патология/норма {{{textfield}}}
Осмотр:
{{{textarea}}}
`

func TestParsePlaceholders(t *testing.T) {
	slots, _ := parseTemplate(clinicTemplate)
	if len(slots) != 8 {
		t.Fatalf("want 8 slots, got %d: %+v", len(slots), slots)
	}
	for i, want := range map[int]string{
		0: "На что жалуется хозяин животного сейчас:",
		2: "Дегельминтизация (дата, препарат): НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ!!!!",
		4: "Конъюнктивит:",
		6: "нижний отдел патология/норма",
	} {
		if lastLine(slots[i].label) != want {
			t.Errorf("slot %d label %q, want %q", i, slots[i].label, want)
		}
	}
	if slots[0].line || !slots[3].line || !slots[4].line || !slots[5].line || slots[7].line {
		t.Fatalf("textfield is a line, textarea is a paragraph: %+v", slots)
	}
}

// A template without placeholders is split into fields too, and filled without
// rewriting the clinic's own words.
func TestParseFreeTemplate(t *testing.T) {
	const tpl = "Диета:\n\nПрепараты:"
	slots, tail := parseTemplate(tpl)
	if len(slots) != 2 || slots[0].label != "Диета:" || slots[1].label != "Препараты:" {
		t.Fatalf("slots: %+v", slots)
	}
	if got := buildDoc(slots, tail, make([]slotAnswer, 2)).Text(); got != "Диета: —\n\nПрепараты: —" {
		t.Fatalf("empty: %q", got)
	}
}

func TestLayoutKeepsTheTemplateText(t *testing.T) {
	c := testCard(val("complaints", "Жалобы", "зуд; покраснение", 0))
	d := layOutCard(t, &layoutModel{}, clinicTemplate, c, "у неё зуд и покраснение")
	got := d.Text()
	for _, keep := range []string{
		"На что жалуется хозяин животного сейчас:\nзуд; покраснение\nСколько времени назад заметил:\n—\n",
		"Дегельминтизация (дата, препарат): НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ!!!!\n—\n",
		"Ринит: —", "верхний отдел —", "нижний отдел —", "Осмотр:\n—",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("missing %q in:\n%s", keep, got)
		}
	}
	if strings.Contains(got, "{{{") {
		t.Fatalf("a placeholder is left:\n%s", got)
	}
}

// Every filled field points at the very phrase it came from, not at all the
// phrases of the card's field.
func TestLayoutLinksEachFieldToItsPhrases(t *testing.T) {
	c := testCard(
		val("complaints", "Жалобы", "чешется ухо", 1),
		val("examination", "Данные осмотра", "лимфоузлы не увеличены; кожа без покраснений", 2, 3),
	)
	d := layOutCard(t, &layoutModel{}, "Жалобы:\n{{{textarea}}}\nЛимфоузлы:\n{{{textarea}}}\nСостояние кожи:\n{{{textarea}}}", c,
		"здравствуйте", "у кота чешется ухо", "так, лимфоузлы не увеличены", "кожа чистая, без покраснений")
	wantText(t, d, "Жалобы:\nчешется ухо\nЛимфоузлы:\nлимфоузлы не увеличены\nСостояние кожи:\nкожа без покраснений")
	for i, want := range [][]int{{1}, {2}, {3}} {
		if !slices.Equal(d.Blocks[i].Sources, want) {
			t.Errorf("block %d sources %v, want %v", i, d.Blocks[i].Sources, want)
		}
	}
	if d.Blocks[0].Key != "complaints" || !slices.Contains(d.Blocks[1].Fields, "examination") {
		t.Fatalf("blocks must name their card fields: %+v", d.Blocks)
	}
}

// The card's words go in as they are: a model asked again has turned «не
// увеличены» into «увеличены».
func TestLayoutDoesNotAskForWhatTheCardSays(t *testing.T) {
	m := &layoutModel{slots: map[string]string{"Лимфоузлы": said("увеличены", "1", "")}}
	c := testCard(val("examination", "Данные осмотра", "лимфоузлы не увеличены, подвижные", 0))
	d := layOutCard(t, m, "Лимфоузлы:\n{{{textarea}}}", c, "лимфоузлы не увеличены, подвижные")
	wantText(t, d, "Лимфоузлы:\nлимфоузлы не увеличены, подвижные")
	if len(m.asks) != 0 {
		t.Fatalf("the model was asked: %v", m.asks)
	}
}

func TestLayoutDropsReadyChoicesNobodySpokeOf(t *testing.T) {
	tpl := "Рвота: да/нет {{{textfield}}}\nДиарея: да/нет {{{textfield}}}\nТургор: патология/норма {{{textfield}}}"
	m := &layoutModel{slots: map[string]string{
		"Рвота":  said("нет", "", "1"),
		"Диарея": said("нет", "1", ""),
		"Тургор": said("норма", "", "3"),
	}}
	c := testCard(val("complaints", "Жалобы", "хромает", 2))
	d := layOutCard(t, m, tpl, c, "рвоты не было", "понятно", "хромает", "садитесь сюда", "спасибо", "до свидания")
	wantText(t, d, "Рвота: нет\nДиарея: —\nТургор: —")
	if !slices.Equal(d.Blocks[0].Sources, []int{0}) {
		t.Fatalf("a ready word points at where it was said: %v", d.Blocks[0].Sources)
	}
}

func TestLayoutDropsWhatItsSourcesDoNotSay(t *testing.T) {
	tpl := "ЧСС: {{{textfield}}}\nЧДД: {{{textfield}}}\nЧто беспокоит владельца сильнее:\n{{{textarea}}}"
	m := &layoutModel{slots: map[string]string{
		"ЧСС":       said("84", "1", ""),
		"беспокоит": said("кашель; пневмоторакс", "", "2"),
	}}
	c := testCard(val("examination", "Данные осмотра", "дыхание 84 в минуту", 0))
	d := layOutCard(t, m, tpl, c, "дыхание восемьдесят четыре в минуту", "сильнее всего беспокоит кашель")
	wantText(t, d, "ЧСС: —\nЧДД: дыхание 84 в минуту\nЧто беспокоит владельца сильнее:\nкашель")
}

// What was before the visit, what was done on it and what is prescribed home
// stay apart.
func TestLayoutKeepsEachFieldToItsCardFields(t *testing.T) {
	tpl := "Лечение, проведенное ранее:\n{{{textarea}}}\nКакие препараты принимает на постоянной основе:\n{{{textarea}}}\n" +
		"Проведенные манипуляции и лечение на приёме:\n{{{textarea}}}\nОСМОТР ПОЛОСТИ ПАСТИ:\n{{{textarea}}}"
	c := testCard(
		val("anamnesis", "Анамнез", "получал энроксил", 0),
		val("examination", "Данные осмотра", "глаз течёт", 1),
		list("tests", "Рекомендованные исследования", Item{Text: "рентген сделан", Sources: []int{2}}),
		list("recommendations", "Рекомендации", Item{Text: "Энроксил 0,07 мл 7 дней", Sources: []int{3}}),
	)
	m := &layoutModel{slots: map[string]string{
		"постоянной основе": said("Энроксил 0,07 мл 7 дней", "4", ""),
		"на приёме":         said("рентген сделан; Энроксил 0,07 мл 7 дней", "3,4", ""),
		"ПОЛОСТИ":           said("глаз течёт", "2", ""),
	}}
	d := layOutCard(t, m, tpl, c, "получал энроксил", "глаз течёт", "рентген сделан", "Энроксил 0,07 мл 7 дней")
	wantText(t, d, "Лечение, проведенное ранее:\nполучал энроксил\nКакие препараты принимает на постоянной основе:\n—\n"+
		"Проведенные манипуляции и лечение на приёме:\nрентген сделан\nОСМОТР ПОЛОСТИ ПАСТИ:\n—")
	// The eye has no field here: it is told, not lost.
	if len(d.Rest) != 1 || !strings.Contains(d.Rest[0].Text, "глаз течёт") || !slices.Equal(d.Rest[0].Sources, []int{1}) {
		t.Fatalf("rest: %+v", d.Rest)
	}
}

// A fact no answer took is put by the model's choice of field only where it may
// go, and into "additional" fields otherwise.
func TestLayoutPlacesWhatIsLeft(t *testing.T) {
	c := testCard(
		val("anamnesis", "Анамнез", "живёт в квартире; осмотр стоматолога год назад", 0, 1),
		val("examination", "Данные осмотра", "желудок полный", 2),
	)
	m := &layoutModel{assign: map[string]string{"желудок": "границу"}}
	d := layOutCard(t, m, "Выезжало ли животное за границу:\n{{{textarea}}}\nАреал обитания:\n{{{textarea}}}\nДополнительные наводящие вопросы:\n{{{textarea}}}", c,
		"живёт в квартире", "осмотр у стоматолога был год назад", "желудок полный")
	wantText(t, d, "Выезжало ли животное за границу:\n—\nАреал обитания:\nживёт в квартире\nДополнительные наводящие вопросы:\nосмотр стоматолога год назад")
	if len(d.Rest) != 1 || !strings.Contains(d.Rest[0].Text, "желудок") {
		t.Fatalf("rest: %+v", d.Rest)
	}
}

func TestLayoutDropsAnEchoedQuestion(t *testing.T) {
	m := &layoutModel{slots: map[string]string{
		"Цель визита": said("1. [абзац] Цель визита:", "1", ""),
		"Повод":       said("Цель визита:", "1", ""),
	}}
	d := layOutCard(t, m, "Цель визита:\n{{{textarea}}}\nПовод:\n{{{textarea}}}", testCard(val("pet_name", "Питомец", "Муся", 0)), "Муся")
	wantText(t, d, "Цель визита:\n—\nПовод:\n—")
}

func TestCleanAnswerKeepsRealAnswers(t *testing.T) {
	for _, c := range []struct{ answer, label, want string }{
		{"Чешется ухо", "Жалобы:", "Чешется ухо"},
		{"3. [абзац] Чешется ухо", "Жалобы:", "Чешется ухо"},
		{"Жалобы:", "Жалобы:", ""},
		{"да", "Рвота: да/нет", "да"},
		{"норма", "ЧСС:", "норма"},
		{"5 лет, кастрирован", "Возраст:", "5 лет, кастрирован"},
	} {
		if got := cleanAnswer(c.answer, []string{c.label, "Другое:"}); got != c.want {
			t.Errorf("cleanAnswer(%q, %q) = %q, want %q", c.answer, c.label, got, c.want)
		}
	}
}

func TestLayoutSplitsFieldsIntoBatchesAndShowsTheTranscript(t *testing.T) {
	var tpl strings.Builder
	m := &layoutModel{slots: map[string]string{}}
	names := strings.Split("альфа бета гамма дельта эпсилон дзета тета йота каппа лямбда омикрон сигма тау ипсилон омега кси пси фи хи ро мю ню эта ита вав кап лам мем нун самех", " ")
	for _, n := range names {
		fmt.Fprintf(&tpl, "Графа %s:\n{{{textarea}}}\n", n)
		m.slots["Графа "+n+":"] = said("ответ "+n, "", "1")
	}
	d := layOutCard(t, m, tpl.String(), testCard(val("pet_name", "Питомец", "Муся")), "ответ "+strings.Join(names, " "))
	slices.Sort(m.sizes) // the batches run side by side
	if !slices.Equal(m.sizes, []int{6, 12, 12}) {
		t.Fatalf("batches: %v", m.sizes)
	}
	for _, ask := range m.asks {
		if !strings.Contains(ask, "РАСШИФРОВКА:\n[Р1] s0: ответ альфа") {
			t.Fatalf("no transcript:\n%s", ask)
		}
	}
	for i, n := range names {
		if d.Blocks[i].Value != "ответ "+n {
			t.Fatalf("field %d: %q", i+1, d.Blocks[i].Value)
		}
	}
}

// A model that loops writes a citation hundreds of digits long. It costs the
// citation, not the card.
func TestLayoutSurvivesARunawayNumber(t *testing.T) {
	m := &layoutModel{slots: map[string]string{"Повод": said("прививка", strings.Repeat("12", 200), "1")}}
	d := layOutCard(t, m, "Повод:\n{{{textarea}}}", testCard(val("pet_name", "Питомец", "Муся")), "пришли на прививка")
	wantText(t, d, "Повод:\nпрививка")
}

func TestLayoutRefusesNothingToLayOut(t *testing.T) {
	g := NewGenerator(&layoutModel{}, VetAppointment)
	for _, r := range []LayoutRequest{{Card: testCard()}, {Template: "tpl"}} {
		if _, err := g.Layout(context.Background(), r); !errors.Is(err, ErrEmptyLayout) {
			t.Fatalf("%+v: %v", r, err)
		}
	}
}

func TestLayoutHash(t *testing.T) {
	base := LayoutRequest{Kind: KindCard, Template: "tpl", Card: testCard(val("complaints", "Жалобы", "зуд"))}
	same := base
	same.Lines, same.Roles = []Line{}, map[string]string{}
	// The doctor's final text is not what the template is filled from.
	edited := *base.Card
	edited.Text, edited.TextEdited, edited.TextDoc = "своё", true, &Doc{}
	written := base
	written.Card = &edited
	if base.Hash() != same.Hash() || base.Hash() != written.Hash() {
		t.Fatal("the same input must keep the hash")
	}
	tpl, kind, card, lines := base, base, base, base
	tpl.Template = "tpl2"
	kind.Kind = KindRecommendations
	card.Card = testCard(val("complaints", "Жалобы", "кашель"))
	lines.Lines = []Line{{Text: "речь"}}
	for _, r := range []LayoutRequest{tpl, kind, card, lines} {
		if r.Hash() == base.Hash() {
			t.Fatalf("the hash must follow %+v", r)
		}
	}
}

func TestTranscriptPhrases(t *testing.T) {
	lines, roles := TranscriptPhrases(
		json.RawMessage(`{"phrases":[{"speaker":"s0","text":"ЧСС 120"},{"speaker":"s1","text":"Чешется"}]}`),
		json.RawMessage(`{"s0":"doctor"}`))
	if len(lines) != 2 || lines[1] != (Line{"s1", "Чешется"}) || roles["s0"] != "doctor" {
		t.Fatalf("got %v %v", lines, roles)
	}
	if lines, _ := TranscriptPhrases(json.RawMessage(`nope`), nil); lines != nil {
		t.Fatal("an unreadable transcript is empty")
	}
}

func TestRuleFor(t *testing.T) {
	for label, want := range map[string][]string{
		"Проведенные манипуляции и лечение на приёме:":     {"tests", "examination"},
		"Лечение, проведенное ранее:":                      {"anamnesis"},
		"АНАМНЕЗ БОЛЕЗНИ\n\nФИЗИКАЛЬНЫЙ ОСМОТР:\n\nРинит:": {"examination"},
		"ЧДД:": {"examination"},
	} {
		r := ruleFor(label)
		if r == nil || !slices.Equal(r.fields, want) {
			t.Errorf("%q: %+v", label, r)
		}
	}
	if ruleFor("Что-то своё:") != nil {
		t.Error("an unknown question is left free")
	}
}

func TestHasStem(t *testing.T) {
	if hasStem("понос", []string{"нос"}) || !hasStem("из носа", []string{"нос"}) || !hasStem("Дёсны", []string{"десн"}) {
		t.Fatal("a stem begins a word, in any case, with ё as е")
	}
}

func TestSegments(t *testing.T) {
	const text = "лимфоузлы — мягкие, подвижные, дёсны красные; слизистые розовые"
	if got := segments(text, []string{"лимфоуз"}, nil); got != "лимфоузлы — мягкие, подвижные" {
		t.Fatalf("got %q", got)
	}
}

func TestDropUnknown(t *testing.T) {
	for in, want := range map[string]string{
		"ЧСС — не указана":                         "",
		"зуд; анализы — не указаны, рвоты, поноса": "зуд",
		"вакцинирован, дата не указана":            "вакцинирован",
		"всё хорошо":                               "всё хорошо",
	} {
		if got := dropUnknown(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func layOutRecommendations(t *testing.T, m *layoutModel, tpl string, c *Card) *Doc {
	t.Helper()
	d, err := NewGenerator(m, VetAppointment).Layout(context.Background(), LayoutRequest{Kind: KindRecommendations, Template: tpl, Card: c})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// The model only picks fields: every prescription reaches the owner word for
// word, whatever the template asks and whatever the model answers.
func TestRecommendationsAreNeverLost(t *testing.T) {
	c := testCard(
		val("diagnosis", "Диагноз", "отит"),
		list("recommendations", "Рекомендации",
			Item{Text: "Синулокс 50 мг 2 раза в день 7 дней"}, Item{Text: "сухой корм убрать"}, Item{Text: "носить воротник"}, Item{Text: "капли в уши 10 дней"}))
	const tpl = "Диета:\n\nПрепараты:"

	d := layOutRecommendations(t, &layoutModel{assign: map[string]string{"корм": "Диета", "воротник": "Препараты"}}, tpl, c)
	wantText(t, d, "Диета: сухой корм убрать\n\nПрепараты:\n1) Синулокс 50 мг 2 раза в день 7 дней\n2) капли в уши 10 дней\n\nДругие рекомендации:\nносить воротник")

	// A model that places nothing loses nothing.
	text := layOutRecommendations(t, &layoutModel{}, tpl, c).Text()
	for _, want := range []string{"Синулокс 50 мг 2 раза в день 7 дней", "сухой корм убрать", "носить воротник", "капли в уши 10 дней"} {
		if !strings.Contains(text, want) {
			t.Errorf("lost %q:\n%s", want, text)
		}
	}
	// The diagnosis goes only where it is asked for.
	if strings.Contains(text, "отит") {
		t.Fatalf("unasked diagnosis:\n%s", text)
	}
}

func TestOwnDoc(t *testing.T) {
	c := testCard(val("complaints", "Жалобы", "зуд", 1), val("diagnosis", "Диагноз", "отит", 2),
		list("recommendations", "Рекомендации", Item{Text: "капли", Sources: []int{5}}, Item{Text: "мазь", Sources: []int{4}}))
	wantText(t, OwnDoc(c, KindCard), "Жалобы: зуд\nДиагноз: отит\nРекомендации:\n1) капли\n2) мазь")
	d := OwnDoc(c, KindRecommendations)
	wantText(t, d, "Диагноз: отит\nРекомендации:\n1) капли\n2) мазь")
	if !slices.Equal(d.Blocks[1].Sources, []int{4, 5}) {
		t.Fatalf("sources: %v", d.Blocks[1].Sources)
	}
}

// The next visit's history and the review read what the doctor left in the
// blocks, not the model's draft under them.
func TestEffective(t *testing.T) {
	c := testCard(val("complaints", "Жалобы", "зуд"), val("diagnosis", "Диагноз", "отит"),
		list("recommendations", "Рекомендации", Item{Text: "капли", Sources: []int{5}}, Item{Text: "мазь"}))
	c.TextEdited, c.RecommendationsEdited = true, true
	c.TextDoc = &Doc{Blocks: []Block{
		{Head: "Жалобы:", Key: "complaints", Value: "кашель", Edited: true},
		{Head: "\nДиагноз:", Key: "diagnosis", Value: "не тронуто"},
		{Head: "\nАппетит:", Value: "хороший", Edited: true},
	}}
	c.RecommendationsDoc = &Doc{Blocks: []Block{{Head: "Препараты:", Key: "recommendations", Value: "1) капли\n2) таблетки", Edited: true}}}
	f := c.Effective().Sections[0].Fields
	if *f[0].Value != "кашель" || *f[1].Value != "отит" {
		t.Fatalf("values: %q %q", *f[0].Value, *f[1].Value)
	}
	if len(f[2].Items) != 2 || f[2].Items[0].Text != "капли" || !slices.Equal(f[2].Items[0].Sources, []int{5}) || f[2].Items[1].Text != "таблетки" {
		t.Fatalf("items: %+v", f[2].Items)
	}
	if *c.Sections[0].Fields[0].Value != "зуд" {
		t.Fatal("the stored card must not change")
	}
	if got := c.editedNotes(); got != "Аппетит: хороший" {
		t.Fatalf("notes: %q", got)
	}
}

func TestEditKeepsTheDoc(t *testing.T) {
	var e Edit
	raw := `{"sections":[],"text":"Жалобы: кашель","text_edited":true,"text_doc":{"blocks":[{"head":"Жалобы:","sep":" ","value":"кашель","sources":[1,99],"key":"complaints","edited":true}]}}`
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	c, ok := ApplyEdit(baseCard(t), e, 10)
	if !ok || c.TextDoc == nil || !slices.Equal(c.TextDoc.Blocks[0].Sources, []int{1}) {
		t.Fatalf("kept: %+v", c.TextDoc)
	}
	stored, _ := json.Marshal(c)
	again, err := Decode(stored)
	if err != nil || again.TextDoc == nil || !again.TextDoc.Blocks[0].Edited {
		t.Fatalf("stored: %v %+v", err, again)
	}
}
