package card

import (
	"slices"
	"testing"
)

func borisLines() []Line {
	return []Line{
		{Speaker: "speaker_0", Text: "Здравствуйте, кладите его на стол."},
		{Speaker: "speaker_0", Text: "В принципе, мы в пределы нормы дыхания входим. 84 дыхательных"},
		{Speaker: "speaker_0", Text: "И опять у нас лимфоузлы воспалились."},
		{Speaker: "speaker_1", Text: "Он ест, пьёт, бегает."},
		{Speaker: "speaker_0", Text: "Сейчас сходим на рентген."},
		{Speaker: "speaker_0", Text: "Ну, у нас опять бронхиальное дерево воспалено. И есть признаки небольшого количества жидкости в лёгких."},
		{Speaker: "speaker_0", Text: "Исключаем микоплазмоз, это у крыс частая история."},
		{Speaker: "speaker_0", Text: "Аллергии нет, меня это радует."},
		{Speaker: "speaker_0", Text: "Дозировку антибиотика я повышаю с 0,05 до 0,07 мл."},
		{Speaker: "speaker_0", Text: "Энроксил выпаиваем раз в день, семь дней."},
	}
}

func TestCheckDropsUnsaidPiecesOnly(t *testing.T) {
	ev := newEvidence(borisLines())
	kept, src := ev.check("микоплазмоз, бактериальная пневмония, аллергическая реакция, травма, пневмоторакс, сердечная недостаточность", []int{6}, true)
	if kept != "микоплазмоз, аллергическая реакция" { // "аллергия" was said; "реакция" is the model's word
		t.Fatalf("kept %q", kept)
	}
	if !slices.Contains(src, 6) {
		t.Fatalf("sources %v", src)
	}
}

func TestCheckDropsAnInventedPrognosis(t *testing.T) {
	ev := newEvidence(borisLines())
	if kept, _ := ev.check("осторожный", []int{5}, true); kept != "" {
		t.Fatalf("kept %q", kept)
	}
}

func TestCheckFindsThePhraseTheModelMissed(t *testing.T) {
	ev := newEvidence(borisLines())
	// Cited the greeting, but phrase 5 says it.
	kept, src := ev.check("признаки небольшого количества жидкости в лёгких", []int{0}, true)
	if kept == "" || !slices.Contains(src, 5) {
		t.Fatalf("kept %q, sources %v", kept, src)
	}
}

func TestCheckIgnoresCountedSources(t *testing.T) {
	ev := newEvidence(borisLines())
	kept, _ := ev.check("нет признаков пневмоторакса или других осложнений", []int{0, 1, 2, 3, 4, 5, 6, 7}, true)
	if kept != "" {
		t.Fatalf("kept %q", kept)
	}
	if !counted([]int{3, 4, 5, 6, 7, 8}) || counted([]int{1, 2, 5, 6, 9}) {
		t.Fatal("counted runs")
	}
}

func TestCheckKeepsWhatWasSaid(t *testing.T) {
	ev := newEvidence(borisLines())
	kept, _ := ev.check("дыхание 84 в минуту; лимфоузлы воспалены", []int{1, 2}, true)
	if kept != "дыхание 84 в минуту; лимфоузлы воспалены" {
		t.Fatalf("kept %q", kept)
	}
	item, _ := ev.checkItem("Энроксил 0,07 мл выпаивать 1 раз в день 7 дней", []int{9})
	if item == "" {
		t.Fatal("a said prescription was dropped")
	}
	if item, _ := ev.checkItem("Капли Тобекс в оба глаза по 1 капле 2 раза в день", []int{9}); item != "" {
		t.Fatalf("an unsaid prescription was kept: %q", item)
	}
}

func TestPiecesKeepParentheses(t *testing.T) {
	parts, _ := pieces("физраствор (ватным диском, не заливать), 2 раза в день; капли")
	want := []string{"физраствор (ватным диском, не заливать)", "2 раза в день", "капли"}
	if !slices.Equal(parts, want) {
		t.Fatalf("%q", parts)
	}
}

func TestNamesHeardAllowsARecognitionSlip(t *testing.T) {
	ev := newEvidence([]Line{{Text: "Даём Диксометазон три дня, Энроксила по 0,07, тобой"}})
	for _, ok := range []string{"Дексаметазон 0,05 мл", "Энроксил 5%", "Диксометазон"} {
		if !ev.namesHeard(ok) {
			t.Errorf("%q: a said name was not heard", ok)
		}
	}
	for _, bad := range []string{"Тобекс в оба глаза", "Падован", "Тобrex"} {
		if ev.namesHeard(bad) {
			t.Errorf("%q: an unsaid name was heard", bad)
		}
	}
}

func TestNumbersMustBeSaid(t *testing.T) {
	ev := newEvidence([]Line{
		{Text: "Дозировку антибиотика я повышаю с 0,05 до 0,07 мл."},
		{Text: "Триста восемьдесят г, правильно?"},
		{Text: "Семнадцатого были. Даём два раза в день, полтора мл."},
		{Text: "Стол чистый, семь дней."},
	})
	for _, ok := range []string{"0,07 мл", "0.05", "380 г", "на 17-е число", "2 раза в день", "1,5 мл", "1 раз в день", "7 дней"} {
		if !ev.numbersHeard(ok) {
			t.Errorf("%q: a said number was not heard", ok)
		}
	}
	for _, bad := range []string{"0,005 мл", "ЧДД 40", "100 мг", "3 дня"} {
		if ev.numbersHeard(bad) {
			t.Errorf("%q: an unsaid number was heard", bad)
		}
	}
}

func TestCheckItemCutsUnsaidDetails(t *testing.T) {
	ev := newEvidence(borisLines())
	got, _ := ev.checkItem("антибиотик Энроксил (Unidox Solubilis) — 0,07 мл внутрь, каждые 12 часов, семь дней", []int{8, 9})
	if got != "антибиотик Энроксил — 0,07 мл внутрь, семь дней" {
		t.Fatalf("kept %q", got)
	}
	if got, _ := ev.checkItem("Дексаметазон — 0,005 мл, 3 дня", []int{8}); got != "" {
		t.Fatalf("an unsaid drug kept: %q", got)
	}
	// A said drug with figures from elsewhere keeps the drug and shows the gaps.
	got, _ = ev.checkItem("энроксил 5% по 0,07 мл выпаивать 1 раз в день 14 дней", []int{9})
	if got != "энроксил ?% по 0,07 мл выпаивать 1 раз в день ? дней" {
		t.Fatalf("kept %q", got)
	}
}

func TestUnsaid(t *testing.T) {
	nums, names := Unsaid(borisLines(), "капли Тобекс 2 раза в день; Энроксил 0,07 мл; Дексаметазон 0,005 мл, 1/2 таблетки")
	if !slices.Equal(nums, []string{"2", "0,005"}) || !slices.Equal(names, []string{"Тобекс", "Дексаметазон"}) {
		t.Fatalf("numbers %v, names %v", nums, names)
	}
}

func TestWeightsInKilosAndGrams(t *testing.T) {
	ev := newEvidence([]Line{{Text: "Так, вес у нас 7 кг 800 г, слизистые розовые."}, {Text: "Вес у нас килограмм 650 г."}})
	for _, ok := range []string{"7,8 кг", "7800 г", "0,65 кг", "650 г"} {
		if !ev.numbersHeard(ok) {
			t.Errorf("%q: a said weight was not heard", ok)
		}
	}
	if ev.numbersHeard("8,7 кг") {
		t.Error("an unsaid weight was heard")
	}
}

func TestOwnerThatIsThePetIsDropped(t *testing.T) {
	for _, tc := range []struct {
		owner, pet string
		keep       bool
	}{
		{"Арчи Джек Расселтерьер", "Арчи", false},
		{"Один", "Борис", false},
		{"Иванова", "Муся", true},
		{"Николаиди Георгий Георгиевич", "Борис", true},
	} {
		owner, pet := tc.owner, tc.pet
		c := &Card{Sections: []SectionValue{{Fields: []FieldValue{{Key: "owner_name", Value: &owner}, {Key: "pet_name", Value: &pet}}}}}
		dropOwnerThatIsThePet(c)
		if kept := c.Sections[0].Fields[0].Value != nil; kept != tc.keep {
			t.Errorf("%q / %q: kept %v", tc.owner, tc.pet, kept)
		}
	}
}

func TestCheckDropsRepeatedPieces(t *testing.T) {
	ev := newEvidence([]Line{{Text: "Опять кашель появился, и отёк глаза."}})
	got, _ := ev.check("кашель, отёк глаза; кашель, отёк глаза; кашель", []int{0}, true)
	if got != "кашель, отёк глаза" {
		t.Fatalf("kept %q", got)
	}
}
