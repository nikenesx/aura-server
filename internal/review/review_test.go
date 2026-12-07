package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/llm"
)

// fakeModel answers with a fixed reply and remembers what it was asked.
type fakeModel struct {
	reply    string
	err      error
	messages []llm.Message
	name     string
	schema   any
	sampling llm.Sampling
	calls    int
}

func (f *fakeModel) JSONStream(_ context.Context, msgs []llm.Message, name string, schema any, s llm.Sampling, onToken func(int)) (json.RawMessage, error) {
	f.calls++
	f.messages, f.name, f.schema, f.sampling = msgs, name, schema, s
	if f.err != nil {
		return nil, f.err
	}
	if onToken != nil {
		onToken(350)
	}
	return json.RawMessage(f.reply), nil
}

// testCard builds a card of the clinic's template. Plain fields come from
// values; recs are the items of the recommendations list, citing phrase 0.
func testCard(values map[string]string, recs ...string) *card.Card {
	c := &card.Card{Template: card.VetAppointment.ID, Roles: map[string]string{}}
	for _, s := range card.VetAppointment.Sections {
		sv := card.SectionValue{Title: s.Title}
		for _, f := range s.Fields {
			fv := card.FieldValue{Key: f.Key, Title: f.Title, List: f.List}
			if f.List {
				for _, r := range recs {
					fv.Items = append(fv.Items, card.Item{Text: r, Sources: []int{0}})
				}
			} else if v, ok := values[f.Key]; ok {
				fv.Value = &v
			}
			sv.Fields = append(sv.Fields, fv)
		}
		c.Sections = append(c.Sections, sv)
	}
	return c
}

var visitLines = []card.Line{
	{Speaker: "speaker_0", Text: "Здравствуйте, что случилось?"},
	{Speaker: "speaker_1", Text: "Кошка третий день не ест, один раз была рвота."},
	{Speaker: "speaker_0", Text: "Сделаем укол мелоксикама 0,5 мл и дадим амоксициллин."},
	{Speaker: "speaker_0", Text: "Амоксициллин по одной таблетке."},
}

var visitRoles = map[string]string{"speaker_0": card.RoleDoctor, "speaker_1": card.RoleOwner}

func titles(items []Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Title)
	}
	return out
}

func find(items []Item, title string) *Item {
	for i := range items {
		if items[i].Title == title {
			return &items[i]
		}
	}
	return nil
}

func TestMakeSendsTheCardTheTranscriptAndOnlyTheHeader(t *testing.T) {
	m := &fakeModel{reply: `{"missed_questions":[],"prescription_issues":[],"differential":[]}`}
	g := NewGenerator(m, "t-lite", 0)
	in := Input{
		Lines: visitLines, Roles: visitRoles,
		Card:    testCard(map[string]string{"pet_name": "Мурка", "complaints": "не ест"}, "Мелоксикам 0,5 мл"),
		Patient: &card.Patient{Name: "Мурка", Species: "кошка", OwnerName: "Иванова"},
	}
	var progress []float64
	out, err := g.Make(context.Background(), in, nil, func(f float64) { progress = append(progress, f) })
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != ModeFull {
		t.Errorf("mode = %q, want full", out.Mode)
	}
	if m.name != "card_review" || m.sampling.MaxTokens != reviewMaxTokens {
		t.Errorf("request = %q %+v", m.name, m.sampling)
	}
	if len(m.messages) != 2 || m.messages[0].Role != "system" || m.messages[1].Role != "user" {
		t.Fatalf("messages = %+v", m.messages)
	}
	user := m.messages[1].Content
	for _, want := range []string{
		"кличка — Мурка", "владелец — Иванова", // the header
		"Жалобы: не ест", "1) Мелоксикам 0,5 мл", // the card
		"[0] врач: Здравствуйте", "[1] владелец: Кошка третий день", // the transcript with roles
	} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt lacks %q:\n%s", want, user)
		}
	}
	if len(progress) == 0 || progress[0] <= 0 || progress[0] > 0.95 {
		t.Errorf("progress = %v", progress)
	}
}

func TestSchemaKeepsTheOrderOfTheFindings(t *testing.T) {
	raw, err := json.Marshal(responseSchema)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	a, b, c := strings.Index(s, "missed_questions"), strings.Index(s, "prescription_issues"), strings.Index(s, "differential")
	if a < 0 || a > b || b > c {
		t.Errorf("properties are out of order: %d %d %d", a, b, c)
	}
	// The model may call a finding a warning, never critical.
	if strings.Contains(s, `"critical"`) {
		t.Error("the schema lets the model rate a finding critical")
	}
	for _, key := range []string{"title", "detail", "sources"} {
		if i, j := strings.Index(s, `"`+key+`"`), strings.Index(s, `"sources":{`); key != "sources" && i > j {
			t.Errorf("%s comes after sources", key)
		}
	}
}

func TestLongTranscriptFallsBackToTheCardAlone(t *testing.T) {
	m := &fakeModel{reply: `{"missed_questions":[{"title":"Не уточнён рацион","detail":"Чем кормят?","severity":"info","sources":[1]}],
		"prescription_issues":[],"differential":[]}`}
	var lines []card.Line
	for i := 0; i < 400; i++ {
		lines = append(lines, card.Line{Speaker: "speaker_0", Text: fmt.Sprintf("Фраза номер %d про кошку и её самочувствие, и ещё немного слов.", i)})
	}
	g := NewGenerator(m, "t-lite", 2500)
	out, err := g.Make(context.Background(), Input{Lines: lines, Card: testCard(map[string]string{"complaints": "не ест"})}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != ModeCardOnly || out.Note == "" {
		t.Errorf("mode %q note %q", out.Mode, out.Note)
	}
	if strings.Contains(m.messages[1].Content, "[0]") {
		t.Error("the transcript was sent anyway")
	}
	// Nothing can be cited without the transcript.
	if len(out.Items) == 0 || len(out.Items[len(out.Items)-1].Sources) != 0 {
		t.Errorf("items = %+v", out.Items)
	}
}

func TestTooLongEvenForTheCardAlone(t *testing.T) {
	m := &fakeModel{}
	_, err := NewGenerator(m, "t-lite", 50).Make(context.Background(), Input{Lines: visitLines, Card: testCard(nil)}, nil, nil)
	if !errors.Is(err, ErrTooLong) || m.calls != 0 {
		t.Errorf("err = %v, calls = %d", err, m.calls)
	}
}

func TestUnavailableModelIsPassedOn(t *testing.T) {
	m := &fakeModel{err: fmt.Errorf("connect: %w", llm.ErrUnavailable)}
	_, err := NewGenerator(m, "t-lite", 0).Make(context.Background(), Input{Lines: visitLines, Card: testCard(nil)}, nil, nil)
	if !errors.Is(err, llm.ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestBadReplyIsAnError(t *testing.T) {
	m := &fakeModel{reply: `[1,2,3]`}
	if _, err := NewGenerator(m, "t-lite", 0).Make(context.Background(), Input{Lines: visitLines, Card: testCard(nil)}, nil, nil); err == nil {
		t.Error("a reply of the wrong shape was accepted")
	}
}

func TestRulesComeFirstAndEverythingIsNumbered(t *testing.T) {
	m := &fakeModel{reply: `{"missed_questions":[{"title":"Не спросили про вакцинацию","detail":"Когда последний раз прививали?","severity":"info","sources":[]}],
		"prescription_issues":[],
		"differential":[{"title":"Панкреатит","detail":"Рвота и отказ от еды.","next_steps":["УЗИ","липаза"],"sources":[1]}]}`}
	c := testCard(map[string]string{"complaints": "не ест, рвота"}, "Мелоксикам 0,5 мл")
	rules := Rules(c)
	out, err := NewGenerator(m, "t-lite", 0).Make(context.Background(), Input{Lines: visitLines, Roles: visitRoles, Card: c}, rules, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range out.Items {
		if it.ID != fmt.Sprintf("r%d", i+1) {
			t.Errorf("item %d has id %q", i, it.ID)
		}
		if it.Sources == nil {
			t.Errorf("item %q has nil sources: it would marshal as null", it.Title)
		}
	}
	d := find(out.Items, "Панкреатит")
	if d == nil || d.Category != CategoryDiagnosis || d.Origin != OriginLLM || !slices.Equal(d.NextSteps, []string{"УЗИ", "липаза"}) {
		t.Fatalf("diagnosis = %+v", d)
	}
	// The weight rule (a warning: there are prescriptions) outranks the diagnosis hint.
	if w := find(out.Items, "Не записан вес животного"); w == nil || w.Severity != SeverityWarning || out.Items[0].ID != w.ID && out.Items[0].Severity != SeverityWarning {
		t.Errorf("items = %v", titles(out.Items))
	}
	if out.Items[len(out.Items)-1].Category != CategoryDiagnosis {
		t.Errorf("diagnoses should come last: %v", titles(out.Items))
	}
}

func TestRulesOnly(t *testing.T) {
	out := RulesOnly(Rules(testCard(nil)), "ИИ недоступен")
	if out.Mode != ModeRulesOnly || out.Note != "ИИ недоступен" || len(out.Items) == 0 || out.Items[0].ID != "r1" {
		t.Errorf("%+v", out)
	}
	raw, err := out.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var back Result
	if err := json.Unmarshal(raw, &back); err != nil || len(back.Items) != len(out.Items) {
		t.Errorf("round trip: %v %s", err, raw)
	}
	if raw, _ := (Output{}).Marshal(); string(raw) != `{"items":[]}` {
		t.Errorf("an empty review marshals as %s", raw)
	}
}

func TestCardHash(t *testing.T) {
	if CardHash([]byte("a")) == CardHash([]byte("b")) || CardHash([]byte("a")) != CardHash([]byte("a")) {
		t.Error("the hash does not tell cards apart")
	}
}
