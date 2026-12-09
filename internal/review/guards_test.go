package review

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/nikenesx/aura-server/internal/card"
)

func assemble(t *testing.T, c map[string]string, r reply, rules ...Item) ([]Item, int) {
	t.Helper()
	return newGuard(visitLines, testCard(c, "Мелоксикам 0,5 мл"), rules).assemble(r)
}

func TestADoseThatDiffersFromWhatWasSaidIsKept(t *testing.T) {
	items, dropped := newGuard(visitLines, testCard(nil, "Мелоксикам 0,05 мл"), nil).assemble(reply{PrescriptionIssues: []finding{
		{Said: "укол мелоксикама 0,5 мл", Written: "Мелоксикам 0,05 мл", Title: "Доза мелоксикама в карте другая", Sources: []int{2}},
	}})
	if dropped != 0 || len(items) != 1 {
		t.Fatalf("items %v, dropped %d", titles(items), dropped)
	}
	it := items[0]
	if it.Severity != SeverityWarning || it.Category != CategoryPrescription ||
		it.Detail != "На приёме: «укол мелоксикама 0,5 мл». В карте: «Мелоксикам 0,05 мл»." || !slices.Equal(it.Sources, []int{2}) {
		t.Fatalf("%+v", it)
	}
}

func TestPrescriptionFindingsMustQuoteTheTranscript(t *testing.T) {
	_, dropped := assemble(t, nil, reply{PrescriptionIssues: []finding{
		// Nobody said 2 мг/кг: the model's own dose.
		{Said: "мелоксикам 2 мг/кг", Written: "Мелоксикам 0,5 мл", Title: "Доза", Sources: []int{2}},
		// No source, a source out of range, a phrase about something else.
		{Said: "амоксициллин по одной таблетке", Written: "", Title: "Нет в карте", Sources: nil},
		{Said: "амоксициллин по одной таблетке", Written: "", Title: "Нет в карте", Sources: []int{99}},
		{Said: "амоксициллин по одной таблетке", Written: "", Title: "Нет в карте", Sources: []int{0}},
		// Said and written the same: no discrepancy.
		{Said: "Мелоксикам 0,5 мл", Written: "Мелоксикам 0,5 мл", Title: "Проверьте", Sources: []int{2}},
		// Written what the card does not say.
		{Said: "амоксициллин по одной таблетке", Written: "Цефтриаксон 1 мл", Title: "Другой препарат", Sources: []int{3}},
	}})
	if dropped != 6 {
		t.Errorf("dropped %d, want 6", dropped)
	}
}

func TestASaidPrescriptionMissingFromTheCardIsKept(t *testing.T) {
	items, _ := assemble(t, nil, reply{PrescriptionIssues: []finding{
		{Said: "Амоксициллин по одной таблетке", Written: "", Title: "Амоксициллин не записан в карту", Sources: []int{3}},
	}})
	it := find(items, "Амоксициллин не записан в карту")
	if it == nil || !strings.HasSuffix(it.Detail, "В карте этого нет.") {
		t.Fatalf("%+v", items)
	}
}

func TestMissedTopicsAreCheckedAgainstTheTranscript(t *testing.T) {
	items, dropped := assemble(t, nil, reply{MissedTopics: []missedTopic{
		{Topic: "vaccination", Why: "инфекция"}, // never mentioned: kept
		{Topic: "vomit_stool", Why: "рвота"},    // "была рвота": dropped
		{Topic: "appetite", Why: "не ест"},      // "не ест": dropped
		{Topic: "horoscope", Why: "звёзды"},     // not on the list: dropped
		{Topic: "vaccination", Why: "ещё раз"},  // a repeat: dropped
	}})
	if dropped != 4 {
		t.Errorf("dropped %d, want 4", dropped)
	}
	it := find(items, "Не спросили про вакцинацию")
	if it == nil || it.Severity != SeverityInfo || it.Origin != OriginLLM || it.Sources == nil {
		t.Fatalf("%+v", items)
	}
}

func TestCardOnlyKeepsNothingFromTheModel(t *testing.T) {
	items, dropped := newGuard(nil, testCard(nil, "Мелоксикам 0,05 мл"), nil).assemble(reply{
		MissedTopics:       []missedTopic{{Topic: "vaccination"}},
		PrescriptionIssues: []finding{{Said: "0,5 мл", Written: "0,05 мл", Title: "Доза", Sources: []int{2}}},
	})
	if len(items) != 0 || dropped != 2 {
		t.Errorf("items %v, dropped %d", titles(items), dropped)
	}
}

func TestMissedTopicsAreCapped(t *testing.T) {
	var many []missedTopic
	for _, t := range missedTopics {
		many = append(many, missedTopic{Topic: t.key})
	}
	items, _ := newGuard([]card.Line{{Text: "Здравствуйте."}}, testCard(nil), nil).assemble(reply{MissedTopics: many})
	if len(items) != maxMissed {
		t.Errorf("kept %d, want %d", len(items), maxMissed)
	}
}

func TestOrderIsMostPressingFirst(t *testing.T) {
	rules := Rules(testCard(map[string]string{"complaints": "рвота"}, "Мелоксикам 0,5 мл"))
	items, _ := assemble(t, map[string]string{"complaints": "рвота"}, reply{
		MissedTopics:       []missedTopic{{Topic: "vaccination"}},
		PrescriptionIssues: []finding{{Said: "амоксициллин по одной таблетке", Title: "Амоксициллин не записан", Sources: []int{3}}},
	}, rules...)
	rank := func(it Item) int { return severityRank(it.Severity)*10 + categoryRank(it.Category) }
	for i := 1; i < len(items); i++ {
		if rank(items[i-1]) > rank(items[i]) {
			t.Errorf("%q before %q", items[i-1].Title, items[i].Title)
		}
	}
	if items[0].Severity != SeverityWarning {
		t.Errorf("first is %+v", items[0])
	}
}

func TestSchemaAsksForNoDiagnoses(t *testing.T) {
	s := string(responseSchema)
	if !json.Valid(responseSchema) {
		t.Fatalf("schema is not JSON:\n%s", s)
	}
	for _, gone := range []string{"differential", "next_steps", `"critical"`, "severity"} {
		if strings.Contains(s, gone) {
			t.Errorf("schema still has %s", gone)
		}
	}
	if !strings.Contains(s, `"vaccination"`) || !strings.Contains(systemPrompt, "vaccination — Не спросили про вакцинацию") {
		t.Error("the topics are not in the schema and the prompt")
	}
}

func TestDiscrepancies(t *testing.T) {
	c := testCard(map[string]string{"weight": "4 кг", "examination": "ЧСС 180"}, "Мелоксикам 0,05 мл", "Амоксициллин по одной таблетке", "капли Тобекс")
	items := Discrepancies(c, visitLines)
	var details []string
	for _, it := range items {
		if it.Severity != SeverityWarning || it.Origin != OriginRule || it.Category != CategoryInconsistency {
			t.Errorf("%+v", it)
		}
		details = append(details, it.Detail)
	}
	want := []string{
		"«Мелоксикам 0,05 мл»: в разговоре не было 0,05. Проверьте.",
		"«капли Тобекс»: в разговоре не было Тобекс. Проверьте.",
		"«4 кг»: в разговоре не было 4. Проверьте.",
		"«ЧСС 180»: в разговоре не было 180. Проверьте.",
	}
	if !slices.Equal(details, want) {
		t.Errorf("got:\n%s", strings.Join(details, "\n"))
	}
	if Discrepancies(c, nil) != nil {
		t.Error("with no transcript nothing can be checked")
	}
}

func TestPrescriptionFindingsPairTheSameDrug(t *testing.T) {
	lines := []card.Line{
		{Text: "Даём Диксометазон три дня, выпаивать."},
		{Text: "Капли тобрекс или ливомициновые в оба глаза."},
	}
	c := testCard(nil, "капли Дексаметазон 0,05 мл 2 раза в день", "капли Тобрекс в оба глаза")
	items, dropped := newGuard(lines, c, nil).assemble(reply{PrescriptionIssues: []finding{
		{Said: "Капли тобрекс или ливомициновые", Written: "капли Дексаметазон 0,05 мл 2 раза в день", Title: "Не тот препарат", Sources: []int{1}},
		{Said: "Диксометазон три дня, выпаивать", Written: "капли Дексаметазон 0,05 мл 2 раза в день", Title: "Стероид внутрь, а не капли", Sources: []int{0}},
	}})
	if dropped != 1 || find(items, "Стероид внутрь, а не капли") == nil {
		t.Errorf("items %v, dropped %d", titles(items), dropped)
	}
}
