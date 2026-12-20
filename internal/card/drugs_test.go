package card

import (
	"strings"
	"testing"
)

const someDrugs = `# a clinic's list
Дексаметазон
Кладакса
Селафорт
Оралвет
Хлоргексидин
Корнам
Успокоин
Смекта
Триттико
Серения
Анестефол
`

func TestGarbledDrugNamesArePutRight(t *testing.T) {
	d := ParseDrugs(someDrugs)
	for heard, want := range map[string]string{
		"капли Диксометазон два раза":   "капли Дексаметазон два раза",
		"дексамитазона ноль пять":       "Дексаметазон ноль пять",
		"даём клодаксу по таблетке":     "даём Кладакса по таблетке",
		"селофорт на холку":             "Селафорт на холку",
		"гель Оралвед на дёсны":         "гель Оралвет на дёсны",
		"промыть хлорогексидином ранку": "промыть Хлоргексидин ранку",
	} {
		got, fixes := d.Correct([]Line{{Text: heard}})
		if got[0].Text != want || len(fixes) != 1 {
			t.Errorf("%q: got %q, %v", heard, got[0].Text, fixes)
		}
	}
}

func TestOrdinaryWordsAndOtherDrugsAreLeftAlone(t *testing.T) {
	d := ParseDrugs(someDrugs)
	for _, heard := range []string{
		"удалили два корней, корнями здоровы, на кормах",   // Корнам
		"надо её успокоить, успокоили и взяли кровь",       // Успокоин
		"Лосьон называется триотик трисс",                  // ПреОтик, not Триттико
		"смерту не боимся, Серёжа подержит, запах сиренью", // Смекта, Серения
		"позовём анестезиолога",                            // Анестефол
		"Дексаметазона ноль пять, Кладаксу дадим",          // already right
	} {
		lines := []Line{{Text: heard}}
		got, fixes := d.Correct(lines)
		if got[0].Text != heard || len(fixes) != 0 {
			t.Errorf("%q became %q: %v", heard, got[0].Text, fixes)
		}
	}
}

func TestCorrectLeavesTheLinesAsTheyWere(t *testing.T) {
	lines := []Line{{Text: "Здравствуйте"}, {Text: "капли Диксометазон"}}
	got, _ := ParseDrugs(someDrugs).Correct(lines)
	if lines[1].Text != "капли Диксометазон" || got[1].Text != "капли Дексаметазон" {
		t.Fatalf("lines %v, corrected %v", lines, got)
	}
	var none *Drugs
	if same, fixes := none.Correct(lines); &same[0] != &lines[0] || fixes != nil {
		t.Fatal("a clinic without a list changes nothing")
	}
}

func TestDrugFixesInTheCardAreShownToTheDoctor(t *testing.T) {
	c := &Card{Sections: []SectionValue{{Title: "Назначения", Fields: []FieldValue{{
		Key: "recommendations", List: true, Items: []Item{{Text: "Дексаметазон 0,5 мл подкожно", Sources: []int{3}}},
	}}}}}
	AddDrugFixes(c, []DrugFix{
		{Line: 3, Heard: "диксометазон", Name: "Дексаметазон"},
		{Line: 4, Heard: "Диксометазон", Name: "Дексаметазон"},
		{Line: 7, Heard: "селофорт", Name: "Селафорт"}, // not in the card
	})
	if len(c.Doubts) != 1 || !strings.Contains(c.Doubts[0].Text, "«диксометазон»") || c.Doubts[0].Sources[0] != 3 {
		t.Fatalf("doubts %+v", c.Doubts)
	}
}
