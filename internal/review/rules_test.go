package review

import (
	"slices"
	"strings"
	"testing"
)

func TestRulesOnAnEmptyCard(t *testing.T) {
	items := Rules(testCard(nil))
	var fields []string
	for _, it := range items {
		if it.Origin != OriginRule || it.Category != CategoryMissedQuestion {
			t.Errorf("unexpected item %+v", it)
		}
		fields = append(fields, it.CardField)
	}
	// No diagnosis rule: with no complaints there is nothing to diagnose.
	if want := []string{"weight", "age", "temperature", "complaints"}; !slices.Equal(fields, want) {
		t.Errorf("fields = %v, want %v", fields, want)
	}
}

func TestRulesLeaveAFullCardAlone(t *testing.T) {
	c := testCard(map[string]string{
		"weight": "4 кг", "age": "5 лет", "temperature": "38,5", "complaints": "не ест", "diagnosis": "гастрит",
	}, "Омепразол 5 мг внутрь 2 раза в день 7 дней")
	if items := Rules(c); len(items) != 0 {
		t.Errorf("a complete card got findings: %v", titles(items))
	}
}

func TestMissingWeightMattersWhenThereArePrescriptions(t *testing.T) {
	without := Rules(testCard(map[string]string{"age": "5 лет", "temperature": "38", "complaints": "кашель", "diagnosis": "ОРВИ"}))
	with := Rules(testCard(map[string]string{"age": "5 лет", "temperature": "38", "complaints": "кашель", "diagnosis": "ОРВИ"}, "Преднизолон 1 мг"))
	if len(without) != 1 || without[0].Severity != SeverityInfo {
		t.Errorf("without prescriptions: %+v", without)
	}
	var w *Item
	for i := range with {
		if with[i].CardField == "weight" {
			w = &with[i]
		}
	}
	if w == nil || w.Severity != SeverityWarning || !strings.Contains(w.Detail, "назначения") {
		t.Errorf("with prescriptions: %+v", with)
	}
}

func TestNoDiagnosisIsAGapOnlyWhenThereAreComplaints(t *testing.T) {
	have := func(c map[string]string) bool {
		for _, it := range Rules(testCard(c)) {
			if it.CardField == "diagnosis" {
				return true
			}
		}
		return false
	}
	if !have(map[string]string{"complaints": "кашель"}) {
		t.Error("complaints without a diagnosis were not flagged")
	}
	if have(map[string]string{"complaints": "кашель", "diagnosis": "ОРВИ"}) || have(nil) {
		t.Error("flagged where there is nothing to flag")
	}
}

func TestIncompletePrescriptions(t *testing.T) {
	base := map[string]string{"weight": "4 кг", "age": "5 лет", "temperature": "38", "complaints": "кашель", "diagnosis": "ОРВИ"}
	tests := []struct {
		rec     string
		missing string // "" when the prescription is fine
	}{
		{"Мелоксикам 0,5 мл подкожно", "кратность приёма и длительность"},
		{"Амоксициллин 1 таблетка 2 раза в день", "длительность"},
		{"Амоксициллин 1 таблетка 7 дней", "кратность"},
		{"Амоксициллин 1 таб. по 12 часов 7 дней", ""},
		{"Амоксициллин 1 таб. каждые 12 часов в течение 7 дней", ""},
		{"Преднизолон 5 мг утром и вечером, курс 5 дней", ""},
		{"Мелоксикам 0,5 мл подкожно однократно", ""},
		{"Витамины 2 капли 1 раз в день до исчезновения симптомов", ""},
		{"Повторный приём через неделю", ""},     // no dose: nothing to complete
		{"Корм диетический, 100 г порциями", ""}, // grams are food, not a dose
	}
	for _, tc := range tests {
		items := Rules(testCard(base, tc.rec))
		if tc.missing == "" {
			if len(items) != 0 {
				t.Errorf("%q: unexpected %v", tc.rec, titles(items))
			}
			continue
		}
		if len(items) != 1 || items[0].Category != CategoryPrescription || !strings.Contains(items[0].Detail, tc.missing) {
			t.Errorf("%q: got %+v, want a note about %s", tc.rec, items, tc.missing)
			continue
		}
		if !strings.Contains(items[0].Detail, tc.rec) || !slices.Equal(items[0].Sources, []int{0}) {
			t.Errorf("%q: the finding does not point at the prescription: %+v", tc.rec, items[0])
		}
	}
}

func TestRulesOnNoCard(t *testing.T) {
	if Rules(nil) != nil {
		t.Error("a nil card has findings")
	}
}

func TestAGapInAPrescriptionIsAWarning(t *testing.T) {
	items := Rules(testCard(nil, "диксометазон по ? мг 2 раза в день 3 дня"))
	var gap *Item
	for i := range items {
		if items[i].Title == "В назначении пропуск" {
			gap = &items[i]
		}
	}
	if gap == nil || gap.Severity != SeverityWarning {
		t.Fatalf("%+v", items)
	}
}
