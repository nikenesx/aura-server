package card

import (
	"context"
	"strings"
	"testing"
	"time"
)

func historyOf() *History {
	return &History{Items: []HistoryItem{
		{Source: HistoryAura, At: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC), AppointmentID: "a1",
			Complaints: "рвота", Diagnosis: "гастрит", Weight: "4,2 кг", Recommendations: []string{"Омез 5 мг 1 раз в день 5 дней"}},
		{Source: HistoryVetManager, At: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), Diagnosis: "вакцинация"},
	}}
}

func TestMakeTellsTheModelTheHistoryAsBackgroundOnly(t *testing.T) {
	m := &fakeModel{reply: reply}
	patient := &Patient{Name: "Муся", History: historyOf()}
	if _, err := newTestGenerator(m).Make(context.Background(), lines, nil, patient, nil); err != nil {
		t.Fatal(err)
	}
	user := m.messages[1].Content
	for _, want := range []string{"Прошлые приёмы этого пациента", "20.11.2026 (приём в Aura)", "диагноз: гастрит",
		"вес: 4,2 кг", "Омез 5 мг", "01.06.2026 (медкарта ВетМенеджера)", "Ничего из них не переноси"} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt lacks %q:\n%s", want, user)
		}
	}
	// The history comes before the transcript, so the transcript stays the last word.
	if strings.Index(user, "Прошлые приёмы") > strings.Index(user, "Расшифровка приёма") {
		t.Error("history must precede the transcript")
	}

	plain := &fakeModel{reply: reply}
	if _, err := newTestGenerator(plain).Make(context.Background(), lines, nil, &Patient{Name: "Муся"}, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain.messages[1].Content, "Прошлые приёмы") {
		t.Error("no history, no block")
	}
}

func TestHistoryFromCardDigestsTheCard(t *testing.T) {
	v := func(s string) *string { return &s }
	c := &Card{Sections: []SectionValue{{Fields: []FieldValue{
		{Key: "complaints", Value: v("  кашель \n третий день ")},
		{Key: "weight", Value: v("5 кг")},
		{Key: "temperature", Value: v("38,5")},
		{Key: "diagnosis"},
		{Key: "recommendations", List: true, Items: []Item{{Text: "Синулокс 1 таб 2 раза"}, {Text: "Покой"}}},
	}}}}
	it := HistoryFromCard(c, "id-1", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	if it.Source != HistoryAura || it.AppointmentID != "id-1" || it.Complaints != "кашель третий день" ||
		it.Weight != "5 кг" || it.Diagnosis != "" || len(it.Recommendations) != 2 {
		t.Fatalf("got %+v", it)
	}
	long := strings.Repeat("слово ", 200)
	if n := len([]rune(Shorten(long, 50))); n > 50 {
		t.Fatalf("shorten kept %d characters", n)
	}
}

func TestRecentWeight(t *testing.T) {
	h := historyOf()
	at := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	if got := h.RecentWeight(at, 30*24*time.Hour); got != "4,2 кг" {
		t.Fatalf("got %q", got)
	}
	if got := h.RecentWeight(at, 7*24*time.Hour); got != "" {
		t.Fatalf("too old: %q", got)
	}
	if (*History)(nil).RecentWeight(at, time.Hour) != "" {
		t.Fatal("nil history")
	}
}
