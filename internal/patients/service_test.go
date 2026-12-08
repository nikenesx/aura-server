package patients

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

type fakeStore struct {
	patients    map[string]store.Patient
	appointment []store.Appointment
	upserts     int
	saved       map[string]json.RawMessage
	adopted     *store.Patient
}

func (f *fakeStore) Patient(_ context.Context, clinicID, id string) (store.Patient, error) {
	if p, ok := f.patients[id]; ok && p.ClinicID == clinicID {
		return p, nil
	}
	return store.Patient{}, store.ErrNotFound
}

func (f *fakeStore) PatientByVMPet(_ context.Context, clinicID, _ string, pet int64) (store.Patient, error) {
	for _, p := range f.patients {
		if p.ClinicID == clinicID && p.VMPetID != nil && *p.VMPetID == pet {
			return p, nil
		}
	}
	return store.Patient{}, store.ErrNotFound
}

func (f *fakeStore) UpsertPatientByVMPet(_ context.Context, p store.Patient) (store.Patient, error) {
	f.upserts++
	p.ID = "p-new"
	f.patients[p.ID] = p
	return p, nil
}

func (f *fakeStore) SaveHistory(_ context.Context, id string, h json.RawMessage) error {
	f.saved = map[string]json.RawMessage{id: h}
	return nil
}

func (f *fakeStore) AdoptPatient(_ context.Context, id, clinicID string, p store.Patient) (store.Patient, error) {
	f.adopted = &p
	return p, nil
}

func (f *fakeStore) SearchPatients(context.Context, string, string, int) ([]store.PatientHit, error) {
	return nil, nil
}

func (f *fakeStore) PatientAppointments(_ context.Context, _ string, before time.Time, limit int) ([]store.Appointment, error) {
	var out []store.Appointment
	for _, a := range f.appointment {
		if a.CreatedAt.Before(before) && len(out) < limit {
			out = append(out, a)
		}
	}
	return out, nil
}

type fakeVM struct {
	c   *vetmanager.Client
	err error
}

func (f fakeVM) For(context.Context, string, string) (*vetmanager.Client, error) { return f.c, f.err }

func vmServer(t *testing.T, routes map[string]string) *vetmanager.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := vetmanager.NewClient(vetmanager.Config{BaseURL: srv.URL, APIKey: "k", Cache: vetmanager.NewCache(), Scope: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func cardJSON(t *testing.T, complaints, diagnosis, weight string) json.RawMessage {
	t.Helper()
	c := &card.Card{Template: card.VetAppointment.ID, Roles: map[string]string{}}
	for _, s := range card.VetAppointment.Sections {
		sv := card.SectionValue{Title: s.Title}
		for _, f := range s.Fields {
			fv := card.FieldValue{Key: f.Key, Title: f.Title, List: f.List}
			switch f.Key {
			case "complaints":
				fv.Value = &complaints
			case "diagnosis":
				fv.Value = &diagnosis
			case "weight":
				fv.Value = &weight
			}
			sv.Fields = append(sv.Fields, fv)
		}
		c.Sections = append(c.Sections, sv)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func ts(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

const medcards = `{"success":true,"data":{"totalCount":3,"medicalcards":[
 {"id":1,"date_create":"2026-05-01 10:00:00","description":"<p>Плановый осмотр</p>","diagnos_text":"Здорова","weight":"4.0"},
 {"id":2,"date_create":"2026-11-20 10:00:00","description":"дубль приёма в Aura","diagnos_text":"Гастрит"},
 {"id":3,"date_create":"2026-12-09 10:00:00","description":"позже, чем текущий приём","diagnos_text":"Будущее"}]}}`

func TestHistoryJoinsAuraAndVetManagerNewestFirst(t *testing.T) {
	pet := int64(55)
	p := store.Patient{ID: "p1", ClinicID: "c1", Name: "Муся", VMPetID: &pet}
	db := &fakeStore{appointment: []store.Appointment{
		{ID: "a2", CreatedAt: ts("2026-11-20 14:00"), Card: cardJSON(t, "рвота", "гастрит", "4,2 кг")},
		{ID: "a1", CreatedAt: ts("2026-10-01 09:00"), Card: cardJSON(t, "кашель", "бронхит", "")},
	}}
	svc := NewService(db, fakeVM{c: vmServer(t, map[string]string{"/rest/api/MedicalCards": medcards})})

	h, err := svc.History(context.Background(), "u1", p, ts("2026-12-08 12:00"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, it := range h.Items {
		ids = append(ids, it.Source+":"+it.AppointmentID+it.At.Format("-01-02"))
	}
	// The VetManager entry of 20 Nov is the Aura appointment of the same day, and
	// the one of 9 Dec is after this appointment: both are left out.
	if want := "aura:a2-11-20 aura:a1-10-01 vetmanager:-05-01"; strings.Join(ids, " ") != want {
		t.Fatalf("items = %v, want %s", ids, want)
	}
	if h.Partial {
		t.Error("nothing was missing")
	}
	if h.Items[0].Weight != "4,2 кг" || h.Items[0].Diagnosis != "гастрит" || h.Items[2].Weight != "4 кг" || h.Items[2].Note != "Плановый осмотр" {
		t.Errorf("digests: %+v", h.Items)
	}
}

func TestHistoryWithoutVetManagerIsNotPartial(t *testing.T) {
	pet := int64(55)
	p := store.Patient{ID: "p1", ClinicID: "c1", VMPetID: &pet}
	db := &fakeStore{appointment: []store.Appointment{{ID: "a1", CreatedAt: ts("2026-10-01 09:00"), Card: cardJSON(t, "кашель", "бронхит", "")}}}
	for name, vm := range map[string]VM{"not connected": fakeVM{err: vetmanager.ErrNotConnected}, "no integration": nil} {
		h, err := NewService(db, vm).History(context.Background(), "u1", p, ts("2026-12-08 12:00"), nil)
		if err != nil || len(h.Items) != 1 || h.Partial {
			t.Errorf("%s: %+v, %v", name, h, err)
		}
	}
}

func TestHistoryIsPartialWhenVetManagerFails(t *testing.T) {
	pet := int64(55)
	p := store.Patient{ID: "p1", ClinicID: "c1", VMPetID: &pet}
	db := &fakeStore{appointment: []store.Appointment{{ID: "a1", CreatedAt: ts("2026-10-01 09:00"), Card: cardJSON(t, "кашель", "бронхит", "")}}}
	svc := NewService(db, fakeVM{c: vmServer(t, nil)}) // every route answers 404
	h, err := svc.History(context.Background(), "u1", p, ts("2026-12-08 12:00"), nil)
	if err != nil || len(h.Items) != 1 || !h.Partial {
		t.Fatalf("Aura's part must survive: %+v, %v", h, err)
	}
}

func TestPatientWithNoVMPetNeverAsksVetManager(t *testing.T) {
	p := store.Patient{ID: "p1", ClinicID: "c1"}
	called := false
	svc := NewService(&fakeStore{}, vmCounter{called: &called})
	if h, err := svc.History(context.Background(), "u1", p, time.Now(), nil); err != nil || !h.Empty() || called {
		t.Fatalf("%+v, %v, called=%v", h, err, called)
	}
}

type vmCounter struct{ called *bool }

func (v vmCounter) For(context.Context, string, string) (*vetmanager.Client, error) {
	*v.called = true
	return nil, vetmanager.ErrNotConnected
}

func TestFitDropsTheOldestButKeepsTheLatest(t *testing.T) {
	long := strings.Repeat("слово ", 100)
	mk := func(day int) card.HistoryItem {
		return card.HistoryItem{Source: card.HistoryAura, At: time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC), Note: long}
	}
	items := []card.HistoryItem{mk(9), mk(8), mk(7), mk(6)}
	one := items[0].Size()
	if got := fit(items, one*2+10); len(got) != 2 || got[0].At.Day() != 9 {
		t.Fatalf("kept %d", len(got))
	}
	if got := fit(items, 5); len(got) != 1 || got[0].At.Day() != 9 {
		t.Fatalf("the latest stays even over budget: %d", len(got))
	}
	if got := fit(nil, 5); len(got) != 0 {
		t.Fatal("nil in, nil out")
	}
}

func TestResolve(t *testing.T) {
	pet := int64(55)
	db := &fakeStore{patients: map[string]store.Patient{
		"p1": {ID: "p1", ClinicID: "c1", Name: "Муся"},
		"p2": {ID: "p2", ClinicID: "c1", Name: "Барсик", VMPetID: &pet},
	}}
	petJSON := `{"success":true,"data":{"totalCount":1,"pet":{"id":77,"alias":"Рекс","birthday":"2019-03-04","breed":{"title":"Лабрадор"},"type":{"title":"Собака"},"owner":{"id":1,"last_name":"Петров","first_name":"Иван"}}}}`
	svc := NewService(db, fakeVM{c: vmServer(t, map[string]string{"/rest/api/pet/77": petJSON})})
	ctx := context.Background()

	if p, err := svc.Resolve(ctx, "c1", "u1", Ref{ID: "p1"}); err != nil || p.Name != "Муся" {
		t.Fatalf("by id: %+v, %v", p, err)
	}
	if _, err := svc.Resolve(ctx, "c2", "u1", Ref{ID: "p1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another clinic's patient: %v", err)
	}
	if p, err := svc.Resolve(ctx, "c1", "u1", Ref{VMPetID: 55}); err != nil || p.ID != "p2" || db.upserts != 0 {
		t.Fatalf("a pet already a patient is not created again: %+v, %v", p, err)
	}
	p, err := svc.Resolve(ctx, "c1", "u1", Ref{VMPetID: 77})
	if err != nil || p.Name != "Рекс" || p.OwnerName != "Петров Иван" || p.Species != "Собака" || p.Birthday == nil || db.upserts != 1 {
		t.Fatalf("a new pet becomes a patient: %+v, %v", p, err)
	}
	if _, err := svc.Resolve(ctx, "c1", "u1", Ref{VMPetID: 78}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown pet: %v", err)
	}
	if _, err := svc.Resolve(ctx, "c1", "u1", Ref{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty ref: %v", err)
	}
	down := NewService(db, fakeVM{err: vetmanager.ErrUnavailable})
	if _, err := down.Resolve(ctx, "c1", "u1", Ref{VMPetID: 78}); !errors.Is(err, ErrVMUnavailable) {
		t.Fatalf("vetmanager down: %v", err)
	}
	none := NewService(db, nil)
	if _, err := none.Resolve(ctx, "c1", "u1", Ref{VMPetID: 78}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no integration: %v", err)
	}
}

func TestSnapshot(t *testing.T) {
	b := time.Date(2020, 5, 1, 0, 0, 0, 0, time.UTC)
	s := Snapshot(store.Patient{ID: "p1", Name: "Муся", Sex: "female", OwnerName: "Иванова", Birthday: &b})
	if s.ID != "p1" || s.Name != "Муся" || s.Birthday != "2020-05-01" || s.OwnerName != "Иванова" {
		t.Fatalf("%+v", s)
	}
}

func TestHistoryForCardKeepsTheSnapshot(t *testing.T) {
	p := store.Patient{ID: "p1", ClinicID: "c1", Name: "Муся"}
	db := &fakeStore{
		patients:    map[string]store.Patient{"p1": p},
		appointment: []store.Appointment{{ID: "a1", CreatedAt: ts("2026-10-01 09:00"), Card: cardJSON(t, "кашель", "бронхит", "")}},
	}
	svc := NewService(db, nil)
	pid := "p1"
	a := store.Appointment{ID: "now", ClinicID: "c1", PatientID: &pid, CreatedAt: ts("2026-12-08 12:00")}

	h, err := svc.HistoryForCard(context.Background(), a)
	if err != nil || len(h.Items) != 1 || len(db.saved["now"]) == 0 {
		t.Fatalf("%+v, %v, saved %v", h, err, db.saved)
	}
	var back card.History
	if err := json.Unmarshal(db.saved["now"], &back); err != nil || back.Items[0].Diagnosis != "бронхит" {
		t.Fatalf("saved snapshot: %s", db.saved["now"])
	}

	// Switched off by the doctor, or no patient: nothing is gathered or saved.
	db.saved = nil
	a.HistoryOff = true
	if h, err := svc.HistoryForCard(context.Background(), a); h != nil || err != nil || db.saved != nil {
		t.Fatalf("history off: %+v, %v, %v", h, err, db.saved)
	}
	a.HistoryOff, a.PatientID = false, nil
	if h, err := svc.HistoryForCard(context.Background(), a); h != nil || err != nil || db.saved != nil {
		t.Fatalf("no patient: %+v, %v, %v", h, err, db.saved)
	}
}

func TestAdoptTakesTheHeaderFromTheCard(t *testing.T) {
	db := &fakeStore{}
	c := &card.Card{Template: card.VetAppointment.ID, Sections: []card.SectionValue{{Fields: []card.FieldValue{
		{Key: "pet_name", Value: ptr("Барсик")}, {Key: "owner_name", Value: ptr("Иванова")},
		{Key: "species", Value: ptr("кот")}, {Key: "sex", Value: ptr("М")},
	}}}}
	raw, _ := json.Marshal(c)
	if _, err := NewService(db, nil).Adopt(context.Background(), store.Appointment{ID: "a", ClinicID: "c1"}, raw); err != nil {
		t.Fatal(err)
	}
	if p := db.adopted; p == nil || p.Name != "Барсик" || p.OwnerName != "Иванова" || p.Species != "кот" || p.Sex != "male" {
		t.Fatalf("%+v", db.adopted)
	}
}

func ptr(s string) *string { return &s }

func TestHistoryIgnoresVetManagerPetsOfAnotherAccount(t *testing.T) {
	pet := int64(55)
	// The patient's pet lives in account "alpha"; the doctor's client has no domain.
	p := store.Patient{ID: "p1", ClinicID: "c1", Name: "Муся", VMPetID: &pet, VMDomain: "alpha"}
	svc := NewService(&fakeStore{}, fakeVM{c: vmServer(t, map[string]string{"/rest/api/MedicalCards": medcards})})
	h, err := svc.History(context.Background(), "u1", p, ts("2026-12-08 12:00"), nil)
	if err != nil || !h.Empty() || h.Partial {
		t.Fatalf("another account's pet must add nothing and not mark the history partial: %+v %v", h, err)
	}
}

func TestHistoryIsMadeOfTheTickedAppointmentsOnly(t *testing.T) {
	pet := int64(55)
	p := store.Patient{ID: "p1", ClinicID: "c1", Name: "Муся", VMPetID: &pet}
	db := &fakeStore{appointment: []store.Appointment{
		{ID: "a2", CreatedAt: ts("2026-11-20 14:00"), Card: cardJSON(t, "рвота", "гастрит", "4,2 кг")},
		{ID: "a1", CreatedAt: ts("2026-10-01 09:00"), Card: cardJSON(t, "кашель", "бронхит", "")},
	}}
	svc := NewService(db, fakeVM{c: vmServer(t, map[string]string{"/rest/api/MedicalCards": medcards})})
	before := ts("2026-12-08 12:00")

	h, err := svc.History(context.Background(), "u1", p, before, []string{"aura:a1", "vm:2"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, it := range h.Items {
		ids = append(ids, it.Source+":"+it.At.Format("01-02"))
	}
	if want := "vetmanager:11-20 aura:10-01"; strings.Join(ids, " ") != want {
		t.Fatalf("items = %v, want %s", ids, want)
	}
	// Nothing ticked is no history, however much there is.
	if h, err := svc.History(context.Background(), "u1", p, before, []string{}); err != nil || !h.Empty() {
		t.Fatalf("empty keys: %v %+v", err, h)
	}
}
