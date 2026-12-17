package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	m := &fakeModel{reply: `{"missed_topics":[],"prescription_issues":[]}`}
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

func TestLongTranscriptIsReviewedWithoutTheModel(t *testing.T) {
	m := &fakeModel{}
	var lines []card.Line
	for i := 0; i < 400; i++ {
		lines = append(lines, card.Line{Speaker: "speaker_0", Text: fmt.Sprintf("Фраза номер %d про кошку и её самочувствие, и ещё немного слов.", i)})
	}
	c := testCard(map[string]string{"complaints": "не ест"}, "Мелоксикам 0,05 мл")
	out, err := NewGenerator(m, "t-lite", 2500).Make(context.Background(), Input{Lines: lines, Card: c}, Rules(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != ModeCardOnly || !strings.Contains(out.Note, "слишком длинная") || m.calls != 0 {
		t.Errorf("mode %q note %q calls %d", out.Mode, out.Note, m.calls)
	}
	// The card is still checked against the conversation: 0,05 was never said.
	if find(out.Items, "В карте то, что на приёме не звучало") == nil || out.Items[0].ID != "r1" {
		t.Errorf("items = %v", titles(out.Items))
	}
}

func TestNoTranscriptIsReviewedWithoutTheModel(t *testing.T) {
	m := &fakeModel{}
	out, err := NewGenerator(m, "t-lite", 0).Make(context.Background(), Input{Card: testCard(nil)}, nil, nil)
	if err != nil || out.Mode != ModeCardOnly || m.calls != 0 || !strings.Contains(out.Note, "Расшифровки нет") {
		t.Errorf("out %+v, err %v, calls %d", out, err, m.calls)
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
	m := &fakeModel{reply: `{"missed_topics":[{"topic":"vaccination","why":"инфекция"}],"prescription_issues":[]}`}
	c := testCard(map[string]string{"complaints": "не ест, рвота"}, "Мелоксикам 0,05 мл")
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
		if it.Category == CategoryDiagnosis {
			t.Errorf("a diagnosis: %+v", it)
		}
	}
	if q := find(out.Items, "Не спросили про вакцинацию"); q == nil || q.Origin != OriginLLM {
		t.Fatalf("items = %v", titles(out.Items))
	}
	// The card's 0,05 мл was never said: the check of the card against the conversation says so.
	if d := find(out.Items, "В карте то, что на приёме не звучало"); d == nil || d.Severity != SeverityWarning {
		t.Fatalf("items = %v", titles(out.Items))
	}
	if out.Items[len(out.Items)-1].Category != CategoryMissedQuestion {
		t.Errorf("questions should come last: %v", titles(out.Items))
	}
	if m.sampling.Temperature != 0 {
		t.Errorf("sampling %+v", m.sampling)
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

func TestDoubtsAreShownForChecking(t *testing.T) {
	c := testCard(map[string]string{"pet_name": "Мурка"})
	c.Doubts = []card.Item{{Text: "Рекомендации: гель 3 раза в день", Sources: []int{2}}}
	it := find(Rules(c), "Проверьте: в карту не внесено")
	if it == nil || !strings.Contains(it.Detail, "гель 3 раза в день") || len(it.Sources) != 1 {
		t.Fatalf("item %+v", it)
	}
}
