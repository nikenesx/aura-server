package review

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nikenesx/aura-server/internal/card"
)

func assemble(t *testing.T, c map[string]string, r reply, rules ...Item) ([]Item, int) {
	t.Helper()
	return newGuard(visitLines, testCard(c, "Мелоксикам 0,5 мл"), rules).assemble(r)
}

func TestInventedDoseIsDropped(t *testing.T) {
	items, dropped := assemble(t, nil, reply{PrescriptionIssues: []finding{
		// 0,5 мл was said and written; 2 мг/кг was said by nobody.
		{Title: "Проверьте дозу мелоксикама", Detail: "В расшифровке 0,5 мл, правильная доза 2 мг/кг.", Severity: "warning", Sources: []int{2}},
		{Title: "Проверьте дозу мелоксикама", Detail: "Сказано 0,5 мл, в карте 0,5 мл: уточните, на какой вес.", Severity: "warning", Sources: []int{2}},
	}})
	if dropped != 1 {
		t.Errorf("dropped = %d", dropped)
	}
	got := 0
	for _, it := range items {
		if it.Category == CategoryPrescription {
			got++
			if strings.Contains(it.Detail, "2 мг/кг") {
				t.Errorf("kept a figure nobody said: %+v", it)
			}
		}
	}
	if got != 1 {
		t.Errorf("kept %d prescription findings, want 1", got)
	}
}

func TestPhraseNumbersAreNotFigures(t *testing.T) {
	items, dropped := assemble(t, nil, reply{PrescriptionIssues: []finding{
		{Title: "Сомнение в назначении", Detail: "В фразе 3 врач назвал амоксициллин [3], а в карте его нет.", Severity: "info", Sources: []int{3}},
	}})
	if dropped != 0 || len(items) == 0 {
		t.Errorf("a citation was taken for a dose: dropped %d, items %v", dropped, titles(items))
	}
}

func TestPrescriptionNeedsASourceItShares(t *testing.T) {
	items, dropped := assemble(t, nil, reply{PrescriptionIssues: []finding{
		{Title: "Нет источника", Detail: "Амоксициллин не подходит.", Severity: "warning", Sources: nil},
		{Title: "Источник вне расшифровки", Detail: "Амоксициллин не подходит.", Severity: "warning", Sources: []int{99}},
		{Title: "Чужая фраза", Detail: "Вакцинация просрочена.", Severity: "warning", Sources: []int{0}},
		{Title: "Антибиотик без длительности", Detail: "Амоксициллин назначен по одной таблетке без срока.", Severity: "warning", Sources: []int{3, 99, 3}},
	}})
	if dropped != 3 {
		t.Errorf("dropped %d, want 3", dropped)
	}
	it := find(items, "Антибиотик без длительности")
	if it == nil || !slices.Equal(it.Sources, []int{3}) {
		t.Errorf("kept = %+v (sources must be cleaned and deduplicated)", it)
	}
}

func TestCardOnlyReviewCitesNothingButChecksAgainstTheCard(t *testing.T) {
	g := newGuard(nil, testCard(nil, "Мелоксикам 0,5 мл подкожно"), nil)
	items, dropped := g.assemble(reply{PrescriptionIssues: []finding{
		{Title: "Проверьте мелоксикам", Detail: "Доза 0,5 мл записана без веса.", Severity: "warning"},
		{Title: "Выдумка", Detail: "Нужно 7 мл эуфиллина.", Severity: "warning"},
	}})
	if dropped != 1 || find(items, "Проверьте мелоксикам") == nil {
		t.Errorf("dropped %d, items %v", dropped, titles(items))
	}
}

func TestQuestionsAlreadyAskedAreDropped(t *testing.T) {
	said := card.Line{Speaker: "speaker_1", Text: "Вакцинация у неё сделана в мае, от глистов обрабатывали."}
	g := newGuard(append(slices.Clone(visitLines), said), testCard(map[string]string{"weight": "4 кг"}), nil)
	items, dropped := g.assemble(reply{MissedQuestions: []finding{
		{Title: "Не уточнён вес", Detail: "Нужен для доз.", Severity: "warning"},              // the weight rules cover it
		{Title: "Не спросили про вакцинацию", Detail: "Привита ли?", Severity: "info"},        // said
		{Title: "Не спросили про обработки от паразитов", Detail: "Когда?", Severity: "info"}, // said
		{Title: "Не спросили про аллергию на препараты", Detail: "Были реакции?", Severity: "info"},
		{Title: "Не выяснено, были ли травмы", Detail: "Падения, драки.", Severity: "info"}, // no known topic
	}})
	if dropped != 3 {
		t.Errorf("dropped %d, want 3; kept %v", dropped, titles(items))
	}
	for _, want := range []string{"Не спросили про аллергию на препараты", "Не выяснено, были ли травмы"} {
		if find(items, want) == nil {
			t.Errorf("lost %q", want)
		}
	}
}

func TestQuestionAboutWeightIsDroppedEvenWhenTheCardLacksIt(t *testing.T) {
	// The rule already says "weight is not recorded"; the model's version is a repeat.
	rule := Item{Category: CategoryMissedQuestion, Severity: SeverityInfo, Origin: OriginRule, CardField: "weight", Title: "Не записан вес животного", Detail: "…"}
	items, dropped := assemble(t, nil, reply{MissedQuestions: []finding{
		{Title: "Вес не уточнён", Detail: "…", Severity: "info"},
		{Title: "Возраст не уточнён", Detail: "…", Severity: "info"},
	}}, rule)
	if dropped != 2 || len(items) != 1 {
		t.Errorf("dropped %d, items %v", dropped, titles(items))
	}
}

func TestDiagnosesNeedSourcesAndAreNeverMoreThanHints(t *testing.T) {
	items, dropped := assemble(t, map[string]string{"diagnosis": "Гастрит"}, reply{Differential: []finding{
		{Title: "Панкреатит", Detail: "Рвота, отказ от еды.", NextSteps: []string{"  липаза ", "", "УЗИ"}, Sources: []int{1}, Severity: "warning"},
		{Title: "Отравление", Detail: "Без опоры на расшифровку.", Sources: nil},
		{Title: "Острый гастрит", Detail: "Подтверждается рвотой.", Sources: []int{1}},
	}})
	if dropped != 1 {
		t.Errorf("dropped %d", dropped)
	}
	p := find(items, "Панкреатит")
	if p == nil || p.Severity != SeverityInfo || !slices.Equal(p.NextSteps, []string{"липаза", "УЗИ"}) {
		t.Errorf("pancreatitis = %+v", p)
	}
	g := find(items, "Острый гастрит")
	if g == nil || !strings.HasPrefix(g.Detail, "Совпадает с диагнозом в карте.") {
		t.Errorf("the card's own diagnosis was not marked: %+v", g)
	}
}

func TestTheModelCannotRaiseACriticalAlarm(t *testing.T) {
	items, _ := assemble(t, nil, reply{
		MissedQuestions: []finding{{Title: "Что-то срочное", Detail: "…", Severity: "critical"}},
	})
	for _, it := range items {
		if it.Severity == SeverityCritical {
			t.Errorf("critical from the model: %+v", it)
		}
	}
}

func TestRepeatsAndExcessAreCut(t *testing.T) {
	var many []finding
	for i := 0; i < 20; i++ {
		many = append(many, finding{Title: fmt.Sprintf("Вопрос про травмы %c", 'а'+i), Detail: "…", Severity: "info"})
	}
	many = append(many, finding{Title: "Вопрос про травмы а!", Detail: "повтор", Severity: "info"})
	items, dropped := assemble(t, nil, reply{MissedQuestions: many})
	llm := 0
	for _, it := range items {
		if it.Origin == OriginLLM {
			llm++
		}
	}
	if llm != maxMissed {
		t.Errorf("kept %d of the model's questions, want %d", llm, maxMissed)
	}
	if dropped != len(many)-maxMissed {
		t.Errorf("dropped %d, want %d", dropped, len(many)-maxMissed)
	}
}

func TestOrderIsMostPressingFirst(t *testing.T) {
	rules := Rules(testCard(map[string]string{"complaints": "рвота"}, "Мелоксикам 0,5 мл"))
	items, _ := assemble(t, map[string]string{"complaints": "рвота"}, reply{
		PrescriptionIssues: []finding{{Title: "Проверьте мелоксикам", Detail: "0,5 мл без веса.", Severity: "warning", Sources: []int{2}}},
		Differential:       []finding{{Title: "Панкреатит", Detail: "Рвота.", Sources: []int{1}}},
	}, rules...)
	rank := func(it Item) int { return severityRank(it.Severity)*10 + categoryRank(it.Category) }
	for i := 1; i < len(items); i++ {
		if rank(items[i-1]) > rank(items[i]) {
			t.Errorf("%q (%s/%s) before %q (%s/%s)", items[i-1].Title, items[i-1].Severity, items[i-1].Category,
				items[i].Title, items[i].Severity, items[i].Category)
		}
	}
	if items[0].Severity != SeverityWarning {
		t.Errorf("first is %+v", items[0])
	}
}

func TestEmptyFindingsAreDropped(t *testing.T) {
	_, dropped := assemble(t, nil, reply{MissedQuestions: []finding{{Title: "", Detail: "x"}, {Title: "x", Detail: "  "}}})
	if dropped != 2 {
		t.Errorf("dropped %d", dropped)
	}
}

func TestQuestionsAreHintsAndCitationsStayOutOfTheText(t *testing.T) {
	items, _ := assemble(t, nil, reply{
		MissedQuestions: []finding{{Title: "Контакт с животными", Detail: "Не уточнено [1, 2] — важно.", Severity: "warning"}},
		Differential:    []finding{{Title: "Панкреатит", Detail: "Рвота [1].", Sources: []int{1}}},
	})
	q := find(items, "Контакт с животными")
	if q == nil || q.Severity != SeverityInfo || strings.Contains(q.Detail, "[") || q.Detail != "Не уточнено — важно." {
		t.Errorf("question = %+v", q)
	}
	if d := find(items, "Панкреатит"); d == nil || d.Detail != "Рвота." {
		t.Errorf("diagnosis = %+v", d)
	}
}
