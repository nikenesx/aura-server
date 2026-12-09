package card

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/nikenesx/aura-server/internal/llm"
)

func TestLayout(t *testing.T) {
	m := &fakeModel{reply: `{"text": "  Жалобы: зуд\nАнамнез: —  "}`}
	g := NewGenerator(m, VetAppointment)
	got, err := g.Layout(context.Background(), "Жалобы:\nАнамнез:", "Жалобы: зуд", "")
	if err != nil || got != "Жалобы: зуд\nАнамнез: —" {
		t.Fatalf("layout: %q, %v", got, err)
	}
	// The model sees both the template and the card, and the rule not to invent.
	if len(m.messages) != 2 || !strings.Contains(m.messages[0].Content, "ТОЛЬКО из КАРТЫ") ||
		!strings.Contains(m.messages[1].Content, "ШАБЛОН:\nЖалобы:\nАнамнез:") || !strings.Contains(m.messages[1].Content, "КАРТА:\nЖалобы: зуд") {
		t.Fatalf("prompt: %+v", m.messages)
	}
}

func TestLayoutRefusesNothingToLayOut(t *testing.T) {
	g := NewGenerator(&fakeModel{reply: `{"text": " "}`}, VetAppointment)
	if _, err := g.Layout(context.Background(), "", "card", ""); !errors.Is(err, ErrEmptyLayout) {
		t.Fatalf("no template: %v", err)
	}
	if _, err := g.Layout(context.Background(), "tpl", "  ", ""); !errors.Is(err, ErrEmptyLayout) {
		t.Fatalf("no card: %v", err)
	}
	if _, err := g.Layout(context.Background(), "tpl", "card", ""); !errors.Is(err, ErrEmptyLayout) {
		t.Fatalf("empty answer: %v", err)
	}
}

func TestLayoutHash(t *testing.T) {
	base := LayoutHash("tpl", "card", "")
	if base != LayoutHash("tpl", "card", "") || base == LayoutHash("tpl2", "card", "") || base == LayoutHash("tpl", "card2", "") || base == LayoutHash("tpl", "card", "речь") {
		t.Fatal("the hash must follow both the template and the card")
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

func TestParseSlots(t *testing.T) {
	slots := parseSlots(clinicTemplate)
	if len(slots) != 8 {
		t.Fatalf("want 8 slots, got %d: %+v", len(slots), slots)
	}
	wantLabel := map[int]string{
		0: "На что жалуется хозяин животного сейчас:",
		2: "Дегельминтизация (дата, препарат): НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ!!!!",
		3: "АНАМНЕЗ БОЛЕЗНИ\n\nФИЗИКАЛЬНЫЙ ОСМОТР:\n\nРинит:",
		4: "Конъюнктивит:",
		5: `Аускультация ДС: верхний отдел патология\норма`,
		6: "нижний отдел патология/норма",
	}
	for i, want := range wantLabel {
		if slots[i].label != want {
			t.Errorf("slot %d label %q, want %q", i, slots[i].label, want)
		}
	}
	if slots[0].line || !slots[3].line || !slots[4].line || !slots[5].line || slots[7].line {
		t.Fatalf("textfield is a line, textarea is a paragraph: %+v", slots)
	}
}

func TestFillTemplateKeepsTheTemplateText(t *testing.T) {
	slots := parseSlots(clinicTemplate)
	answers := []string{"Зуд\nи покраснение", " ", "—", "нет", "есть", "норма", "норма\nнорма", ""}
	got := fillTemplate(clinicTemplate, slots, answers)
	// The template's own words, notes and order are untouched; only the placeholders change.
	for _, keep := range []string{
		"На что жалуется хозяин животного сейчас:\nЗуд\nи покраснение\nСколько времени назад заметил:\n—\n",
		"Дегельминтизация (дата, препарат): НАЗНАЧИТЬ В РЕКОМЕНДАЦИЯХ!!!!\n—\n",
		"Ринит: нет\n", "Конъюнктивит: есть\n", "верхний отдел норма\n", "нижний отдел норма; норма\nОсмотр:\n—",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("missing %q in:\n%s", keep, got)
		}
	}
	if strings.Contains(got, "{{{") {
		t.Fatalf("a placeholder is left:\n%s", got)
	}
	if !strings.HasSuffix(got, "Осмотр:\n—") {
		t.Fatalf("tail: %q", got[len(got)-30:])
	}
}

func TestLayoutFillsSlotsFromTheCard(t *testing.T) {
	m := &fakeModel{reply: slotsReply("Зуд", "2 недели", "—", "нет", "—", "—", "—", "Чистые уши")}
	g := NewGenerator(m, VetAppointment)
	got, err := g.Layout(context.Background(), clinicTemplate, "Жалобы: зуд 2 недели\nДанные осмотра: ринита нет, чистые уши", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "На что жалуется хозяин животного сейчас:\nЗуд\n") || !strings.Contains(got, "Ринит: нет") {
		t.Fatalf("filled:\n%s", got)
	}
	// The model sees the fields as a numbered list and the card, and answers by count.
	user := m.messages[1].Content
	if !strings.Contains(user, "Поле 1 (абзац): «На что жалуется") || !strings.Contains(user, "Поле 4 (строка): «АНАМНЕЗ БОЛЕЗНИ ФИЗИКАЛЬНЫЙ ОСМОТР: Ринит:»") || !strings.Contains(user, "КАРТА:\n[К1] Жалобы: зуд 2 недели") {
		t.Fatalf("prompt:\n%s", user)
	}
	props := m.schema.(map[string]any)["properties"].(map[string]any)["slots"].(map[string]any)
	if props["minItems"] != 8 || props["maxItems"] != 8 {
		t.Fatalf("schema: %v", props)
	}
	// A short answer list is padded with dashes instead of failing the copy.
	m2 := &fakeModel{reply: slotsReply("Зуд")}
	got, err = NewGenerator(m2, VetAppointment).Layout(context.Background(), clinicTemplate, "card", "")
	if err != nil || !strings.Contains(got, "Сколько времени назад заметил:\n—") {
		t.Fatalf("short answer: %v\n%s", err, got)
	}
}

// slotsReply is what the model answers: one {n, answer} per field, in order.
func slotsReply(answers ...string) string {
	var items []string
	for i, a := range answers {
		b, _ := json.Marshal(map[string]any{"n": i + 1, "answer": a, "card": []int{1, 2}, "phrases": []int{}})
		items = append(items, string(b))
	}
	return `{"slots": [` + strings.Join(items, ",") + `]}`
}

func TestLayoutDropsAnEchoedQuestion(t *testing.T) {
	// A model that repeats the question instead of answering must not put it into the card.
	echo := []string{
		"1. [абзац] На что жалуется хозяин животного сейчас:",
		"Поле 2 (абзац): «Сколько времени назад заметил:»",
		"Сколько времени назад заметил:",
		"4. [строка] АНАМНЕЗ БОЛЕЗНИ ФИЗИКАЛЬНЫЙ ОСМОТР: Ринит:",
		"[строка]", "", "норма", "Чистые уши",
	}
	g := NewGenerator(&fakeModel{reply: slotsReply(echo...)}, VetAppointment)
	got, err := g.Layout(context.Background(), clinicTemplate, "Осмотр: чистые уши", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "[абзац]") || strings.Contains(got, "[строка]") || strings.Contains(got, "Поле ") {
		t.Fatalf("an echoed question reached the card:\n%s", got)
	}
	for _, want := range []string{
		"На что жалуется хозяин животного сейчас:\n—\nСколько времени назад заметил:\n—\n",
		"Ринит: —", "Аускультация ДС: верхний отдел —", "нижний отдел норма\nОсмотр:\nЧистые уши",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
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

// batchModel answers every batch with a dash per field and remembers what it was asked.
type batchModel struct {
	mu    sync.Mutex
	asks  []string
	sizes []int
}

func (b *batchModel) JSONStream(_ context.Context, messages []llm.Message, _ string, schema any, _ llm.Sampling, _ func(int)) (json.RawMessage, error) {
	n := schema.(map[string]any)["properties"].(map[string]any)["slots"].(map[string]any)["maxItems"].(int)
	user := messages[1].Content
	b.mu.Lock()
	b.asks = append(b.asks, user)
	b.sizes = append(b.sizes, n)
	b.mu.Unlock()
	// The field numbers asked for: "Поле N (".
	var items []string
	for _, m := range regexp.MustCompile(`Поле (\d+) \(`).FindAllStringSubmatch(user, -1) {
		items = append(items, `{"n":`+m[1]+`,"answer":"ответ `+m[1]+`","card":[1],"phrases":[]}`)
	}
	return json.RawMessage(`{"slots":[` + strings.Join(items, ",") + `]}`), nil
}

func TestLayoutSplitsFieldsIntoBatchesAndShowsTheTranscript(t *testing.T) {
	var tpl strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&tpl, "Вопрос %d:\n{{{textarea}}}\n", i)
	}
	m := &batchModel{}
	got, err := NewGenerator(m, VetAppointment).Layout(context.Background(), tpl.String(), "ответы: ответ 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30", "врач: ЧСС 120")
	if err != nil {
		t.Fatal(err)
	}
	sort.Ints(m.sizes) // the batches run side by side
	if len(m.asks) != 3 || m.sizes[0] != 6 || m.sizes[1] != 12 || m.sizes[2] != 12 {
		t.Fatalf("batches: %v", m.sizes)
	}
	for _, ask := range m.asks {
		if !strings.Contains(ask, "РАСШИФРОВКА:\n[Р1] врач: ЧСС 120") {
			t.Fatalf("no transcript:\n%s", ask)
		}
	}
	// Every field gets its own answer, whatever batch it was in.
	for _, want := range []string{"Вопрос 1:\nответ 1\n", "Вопрос 13:\nответ 13\n", "Вопрос 30:\nответ 30"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestTranscriptText(t *testing.T) {
	got := TranscriptText(
		json.RawMessage(`{"phrases":[{"speaker":"s0","text":"ЧСС 120"},{"speaker":"s1","text":" Чешется "}]}`),
		json.RawMessage(`{"s0":"doctor","s1":"owner"}`))
	if got != "врач: ЧСС 120\nвладелец: Чешется" {
		t.Fatalf("got %q", got)
	}
	if TranscriptText(json.RawMessage(`nope`), nil) != "" {
		t.Fatal("an unreadable transcript is empty")
	}
}

func TestFillTemplateDropsReadyChoices(t *testing.T) {
	tpl := "Рвота: да/нет {{{textfield}}}\nверхний отдел патология\\норма {{{textfield}}}\nнижний отдел патология/норма  {{{textfield}}}\nРинит: {{{textfield}}}\nЛимфоузлы: патология/норма, размер\n{{{textarea}}}"
	slots := parseSlots(tpl)
	got := fillTemplate(tpl, slots, []string{"да", "норма", "", "нет", "без патологии"})
	want := "Рвота: да\nверхний отдел норма\nнижний отдел —\nРинит: нет\nЛимфоузлы: патология/норма, размер\nбез патологии"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLayoutDropsWhatItsSourcesDoNotSay(t *testing.T) {
	tpl := "ЧСС: {{{textfield}}}\nЧДД: {{{textfield}}}\nЛечение ранее:\n{{{textarea}}}\nКомментарии:\n{{{textarea}}}\nРинит: {{{textfield}}}"
	reply := `{"slots":[
		{"n":1,"answer":"84","card":[2],"phrases":[]},
		{"n":2,"answer":"84","card":[2],"phrases":[]},
		{"n":3,"answer":"ингаляции Пульмикорт","card":[4],"phrases":[]},
		{"n":4,"answer":"микоплазмоз; пневмоторакс; сердечная недостаточность","card":[3],"phrases":[]},
		{"n":5,"answer":"да","card":[],"phrases":[]}]}`
	card := "Жалобы: кашель\nДанные осмотра: дыхание 84 в минуту\nДифференциальный диагноз: микоплазмоз\nАнамнез: ингаляции Пульмикорт делали"
	got, err := NewGenerator(&fakeModel{reply: reply}, VetAppointment).Layout(context.Background(), tpl, card, "владелец: ингаляции Пульмикорт делали две недели")
	if err != nil {
		t.Fatal(err)
	}
	want := "ЧСС: —\nЧДД: 84\nЛечение ранее:\nингаляции Пульмикорт\nКомментарии:\nмикоплазмоз\nРинит: —"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLayoutKeepsEachFieldToItsCardFields(t *testing.T) {
	tpl := "Лечение, проведенное ранее:\n{{{textarea}}}\nКакие препараты принимает на постоянной основе:\n{{{textarea}}}\n" +
		"Проведенные манипуляции и лечение на приёме:\n{{{textarea}}}\nОСМОТР ПОЛОСТИ ПАСТИ:\n{{{textarea}}}\nВзяты анализы:\n{{{textarea}}}"
	card := "Жалобы: возобновился кашель\nАнамнез: получал энроксил\nДанные осмотра: глаз течёт; зубы чистые\nДиагноз: бронхопневмония\n" +
		"Рекомендованные исследования: рентген — сделано\nРекомендации:\n1) Энроксил 0,07 мл 7 дней"
	reply := `{"slots":[
		{"n":1,"answer":"возобновился кашель","card":[1],"phrases":[]},
		{"n":2,"answer":"Энроксил 0,07 мл 7 дней","card":[7],"phrases":[]},
		{"n":3,"answer":"рентген — сделано; Энроксил 0,07 мл 7 дней","card":[5,7],"phrases":[]},
		{"n":4,"answer":"глаз течёт","card":[3],"phrases":[]},
		{"n":5,"answer":"бронхопневмония","card":[4],"phrases":[]}]}`
	m := &fakeModel{reply: reply}
	got, err := NewGenerator(m, VetAppointment).Layout(context.Background(), tpl, card, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "Лечение, проведенное ранее:\n—\nКакие препараты принимает на постоянной основе:\n—\n" +
		"Проведенные манипуляции и лечение на приёме:\nрентген — сделано\nОСМОТР ПОЛОСТИ ПАСТИ:\n—\nВзяты анализы:\n—"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(m.messages[1].Content, "«Лечение, проведенное ранее:» — бери только из: Анамнез\n") {
		t.Fatalf("prompt:\n%s", m.messages[1].Content)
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

func TestLayoutKeepsThePiecesAboutTheField(t *testing.T) {
	tpl := "Положение тела в пространстве (габитус):\n{{{textarea}}}\nКакие препараты принимает на постоянной основе:\n{{{textarea}}}"
	card := "Анамнез: лечился энроксилом; наполнитель заменён\nДанные осмотра: состояние удовлетворительное; слизистые розовые"
	reply := `{"slots":[
		{"n":1,"answer":"состояние удовлетворительное; слизистые розовые","card":[2],"phrases":[]},
		{"n":2,"answer":"лечился энроксилом; наполнитель заменён","card":[1],"phrases":[]}]}`
	got, err := NewGenerator(&fakeModel{reply: reply}, VetAppointment).Layout(context.Background(), tpl, card, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "Положение тела в пространстве (габитус):\nсостояние удовлетворительное\nКакие препараты принимает на постоянной основе:\nлечился энроксилом"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
