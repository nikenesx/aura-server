package review

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
)

func testHistory() *card.History {
	return &card.History{Items: []card.HistoryItem{{
		Source: card.HistoryAura, At: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		Complaints: "рвота", Diagnosis: "гастрит", Weight: "4,2 кг",
	}}}
}

func TestReviewPromptCarriesTheHistoryWithAWarningNotToAskAgain(t *testing.T) {
	m := &fakeModel{reply: `{"missed_questions":[],"prescription_issues":[],"differential":[]}`}
	in := Input{
		Lines: visitLines, Roles: visitRoles, Card: testCard(nil),
		Patient: &card.Patient{Name: "Мурка", History: testHistory()},
	}
	if _, err := NewGenerator(m, "t-lite", 0).Make(context.Background(), in, nil, nil); err != nil {
		t.Fatal(err)
	}
	user := m.messages[1].Content
	for _, want := range []string{"Прошлые приёмы этого пациента", "вес: 4,2 кг", "Не предлагай спросить", "20.11.2026"} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}

	plain := &fakeModel{reply: m.reply}
	in.Patient = &card.Patient{Name: "Мурка"}
	if _, err := NewGenerator(plain, "t-lite", 0).Make(context.Background(), in, nil, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain.messages[1].Content, "Прошлые приёмы") {
		t.Error("no history, no block")
	}
}

func TestHistoryIsDroppedBeforeTheTranscript(t *testing.T) {
	h := testHistory()
	h.Items[0].Note = strings.Repeat("длинная заметка ", 20)
	in := Input{Lines: visitLines, Roles: visitRoles, Card: testCard(nil), Patient: &card.Patient{Name: "Мурка", History: h}}
	withAll := estimateTokens(messages(in, true))
	without := estimateTokens(messages(in.withoutHistory(), true))
	if without >= withAll {
		t.Fatal("test setup: history must add to the prompt")
	}

	m := &fakeModel{reply: `{"missed_questions":[],"prescription_issues":[],"differential":[]}`}
	// A limit between the two sizes: the history does not fit, the transcript does.
	out, err := NewGenerator(m, "t-lite", (withAll+without)/2).Make(context.Background(), in, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != ModeFull || !strings.Contains(out.Note, "Прошлые приёмы не вошли") {
		t.Errorf("mode = %s, note = %q", out.Mode, out.Note)
	}
	if strings.Contains(m.messages[1].Content, "Прошлые приёмы") || !strings.Contains(m.messages[1].Content, "[0]") {
		t.Error("the history should go, the transcript stay")
	}
}

func TestRecentWeightFromHistorySilencesTheWeightRule(t *testing.T) {
	c := testCard(map[string]string{"age": "5 лет", "temperature": "38", "complaints": "кашель", "diagnosis": "ОРВИ"})
	today := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	if items := RulesWithHistory(c, testHistory(), today); len(items) != 0 {
		t.Errorf("a weight from 18 days ago is known: %v", titles(items))
	}
	if items := RulesWithHistory(c, testHistory(), today.AddDate(0, 3, 0)); len(items) != 1 {
		t.Errorf("a weight from months ago is not: %v", titles(items))
	}
	if items := RulesWithHistory(c, nil, today); len(items) != 1 {
		t.Errorf("no history: %v", titles(items))
	}
}
