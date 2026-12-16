package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestClinicSettingsTemplate(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	cs, err := e.DB.ClinicSettings(ctx, u.ClinicID)
	if err != nil || cs.CardTemplate != "" || cs.UpdatedAt != nil {
		t.Fatalf("nothing set: %+v, %v", cs, err)
	}
	if err := e.DB.SetCardTemplate(ctx, u.ClinicID, u.ID, "Жалобы:"); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.SetCardTemplate(ctx, u.ClinicID, u.ID, "Жалобы:\nАнамнез:"); err != nil {
		t.Fatal(err)
	}
	cs, _ = e.DB.ClinicSettings(ctx, u.ClinicID)
	if cs.CardTemplate != "Жалобы:\nАнамнез:" || cs.UpdatedAt == nil {
		t.Fatalf("after update: %+v", cs)
	}
	if err := e.DB.SetCardTemplate(ctx, u.ClinicID, u.ID, strings.Repeat("я", store.MaxCardTemplate+1)); !errors.Is(err, store.ErrTooLong) {
		t.Fatalf("too long: %v", err)
	}
}

func TestSetUserName(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	if err := e.DB.SetUserName(ctx, u.ID, " Петрова ", "Анна"); err != nil {
		t.Fatal(err)
	}
	got, err := e.DB.UserByUsername(ctx, "anna")
	if err != nil || got.LastName != "Петрова" || got.FirstName != "Анна" || got.DisplayName != "Петрова Анна" {
		t.Fatalf("renamed: %+v, %v", got, err)
	}
	if err := e.DB.SetUserName(ctx, store.NewID(), "А", "Б"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestSplitName(t *testing.T) {
	for in, want := range map[string][2]string{
		"Иванова Мария Петровна": {"Иванова", "Мария Петровна"}, "Иванова": {"Иванова", ""}, "  ": {"", ""}, "Dr. Admin": {"Dr.", "Admin"},
	} {
		if l, f := store.SplitName(in); l != want[0] || f != want[1] {
			t.Errorf("SplitName(%q) = %q, %q", in, l, f)
		}
	}
}

func TestTemplateTextKeptPerAppointment(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	id := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	if _, err := e.DB.TemplateText(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	// One kept before the blocks were is made again.
	_ = e.DB.SaveTemplateText(ctx, id, store.LaidOut{Hash: "h0", Text: "old"})
	if _, err := e.DB.TemplateText(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("without blocks: %v", err)
	}
	_ = e.DB.SaveTemplateText(ctx, id, store.LaidOut{Hash: "h1", Text: "one", Doc: []byte(`{"blocks":[]}`)})
	_ = e.DB.SaveTemplateText(ctx, id, store.LaidOut{Hash: "h2", Text: "two", Doc: []byte(`{"blocks":[]}`)})
	if l, err := e.DB.TemplateText(ctx, id); err != nil || l.Hash != "h2" || l.Text != "two" || string(l.Doc) != `{"blocks": []}` {
		t.Fatalf("kept: %+v %v", l, err)
	}
}

func TestRecommendationsTemplateAndText(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	if err := e.DB.SetRecommendationsTemplate(ctx, u.ClinicID, u.ID, "Памятка"); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.SetCardTemplate(ctx, u.ClinicID, u.ID, "Карта"); err != nil {
		t.Fatal(err)
	}
	cs, err := e.DB.ClinicSettings(ctx, u.ClinicID)
	if err != nil || cs.RecommendationsTemplate != "Памятка" || cs.CardTemplate != "Карта" {
		t.Fatalf("settings: %+v %v", cs, err)
	}
	id := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	if _, err := e.DB.RecommendationsText(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	_ = e.DB.SaveRecommendationsText(ctx, id, store.LaidOut{Hash: "h1", Text: "one", Doc: []byte(`{"blocks":[]}`)})
	_ = e.DB.SaveRecommendationsText(ctx, id, store.LaidOut{Hash: "h2", Text: "two", Doc: []byte(`{"blocks":[]}`)})
	if l, err := e.DB.RecommendationsText(ctx, id); err != nil || l.Hash != "h2" || l.Text != "two" || string(l.Doc) != `{"blocks": []}` {
		t.Fatalf("kept: %+v %v", l, err)
	}
	if _, err := e.DB.TemplateText(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the card's laid-out text is apart: %v", err)
	}
}

func TestCardTemplates(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	if _, err := e.DB.CardTemplateFor(ctx, u.ClinicID, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	first, err := e.DB.CreateCardTemplate(ctx, u.ClinicID, u.ID, "Общий", "А")
	if err != nil || !first.IsDefault || first.UpdatedByName != "anna" {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := e.DB.CreateCardTemplate(ctx, u.ClinicID, u.ID, "Гастро", "Б")
	if err != nil || second.IsDefault {
		t.Fatalf("second: %+v %v", second, err)
	}
	if _, err := e.DB.CreateCardTemplate(ctx, u.ClinicID, u.ID, " ", "Б"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("empty label: %v", err)
	}
	// The chosen one, or the default when the id is not the clinic's.
	if got, _ := e.DB.CardTemplateFor(ctx, u.ClinicID, &second.ID); got.ID != second.ID {
		t.Fatalf("chosen: %+v", got)
	}
	stranger := store.NewID()
	if got, _ := e.DB.CardTemplateFor(ctx, u.ClinicID, &stranger); got.ID != first.ID {
		t.Fatalf("fallback: %+v", got)
	}
	// One default at a time.
	if err := e.DB.UpdateCardTemplate(ctx, u.ClinicID, u.ID, second.ID, "Гастро", "Б2", true); err != nil {
		t.Fatal(err)
	}
	list, _ := e.DB.CardTemplates(ctx, u.ClinicID)
	if len(list) != 2 || list[0].ID != second.ID || !list[0].IsDefault || list[1].IsDefault || list[0].Body != "Б2" {
		t.Fatalf("list: %+v", list)
	}
	// The default deleted: the other takes its place; an appointment of it goes back to the default.
	id := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	if err := e.DB.SetAppointmentCardTemplate(ctx, u.ClinicID, id, &second.ID); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.DB.Appointment(ctx, id, ""); a.CardTemplateID == nil || *a.CardTemplateID != second.ID {
		t.Fatalf("chosen for the appointment: %v", a.CardTemplateID)
	}
	if err := e.DB.DeleteCardTemplate(ctx, u.ClinicID, second.ID); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.DB.Appointment(ctx, id, ""); a.CardTemplateID != nil {
		t.Fatalf("a deleted template is forgotten: %v", *a.CardTemplateID)
	}
	if got, _ := e.DB.CardTemplateFor(ctx, u.ClinicID, nil); got.ID != first.ID || !got.IsDefault {
		t.Fatalf("new default: %+v", got)
	}
	// The legacy setter edits the default and removes it with an empty text.
	if err := e.DB.SetCardTemplate(ctx, u.ClinicID, u.ID, "НОВЫЙ"); err != nil {
		t.Fatal(err)
	}
	if cs, _ := e.DB.ClinicSettings(ctx, u.ClinicID); cs.CardTemplate != "НОВЫЙ" {
		t.Fatalf("legacy: %+v", cs)
	}
	if err := e.DB.SetCardTemplate(ctx, u.ClinicID, u.ID, ""); err != nil {
		t.Fatal(err)
	}
	if list, _ := e.DB.CardTemplates(ctx, u.ClinicID); len(list) != 0 {
		t.Fatalf("removed: %+v", list)
	}
}
