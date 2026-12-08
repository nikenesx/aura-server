package store_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func addPatientAppt(t *testing.T, e *storetest.Env, u store.User, patientID *string, status store.Status, at time.Time) string {
	t.Helper()
	id := store.NewID()
	err := e.DB.CreateAppointment(ctx, store.Appointment{
		ID: id, ClinicID: u.ClinicID, UserID: u.ID, Filename: "a.m4a", AudioKey: id + ".m4a", AudioBytes: 10,
		Status: status, CreatedAt: at, PatientID: patientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPatientUpsertByVMPet(t *testing.T) {
	e := storetest.New(t)
	pet := int64(22)
	p, err := e.DB.UpsertPatientByVMPet(ctx, store.Patient{ClinicID: e.Clinic.ID, Name: "Муся", VMPetID: &pet})
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.DB.UpsertPatientByVMPet(ctx, store.Patient{ClinicID: e.Clinic.ID, Name: "Муся-2", OwnerName: "Иванова", VMPetID: &pet})
	if err != nil || again.ID != p.ID || again.Name != "Муся-2" || again.OwnerName != "Иванова" {
		t.Fatalf("the same pet must stay one patient and refresh its header: %+v, %v", again, err)
	}
	got, err := e.DB.PatientByVMPet(ctx, e.Clinic.ID, "", 22)
	if err != nil || got.ID != p.ID {
		t.Fatalf("by vm pet: %+v, %v", got, err)
	}
	if _, err := e.DB.PatientByVMPet(ctx, e.Clinic.ID, "", 99); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown pet: %v", err)
	}
}

func TestSearchPatients(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	barsik, _ := e.DB.CreatePatient(ctx, store.Patient{ClinicID: u.ClinicID, Name: "Барсик", OwnerName: "Иванова"})
	musya, _ := e.DB.CreatePatient(ctx, store.Patient{ClinicID: u.ClinicID, Name: "Муся", OwnerName: "Петров"})
	now := time.Now()
	addPatientAppt(t, e, u, &barsik.ID, store.StatusDone, now.Add(-48*time.Hour))
	addPatientAppt(t, e, u, &barsik.ID, store.StatusDone, now.Add(-24*time.Hour))
	addPatientAppt(t, e, u, &barsik.ID, store.StatusQueued, now) // not finished: does not count
	addPatientAppt(t, e, u, &musya.ID, store.StatusDone, now.Add(-time.Hour))

	hits, err := e.DB.SearchPatients(ctx, u.ClinicID, "", 10)
	if err != nil || len(hits) != 2 || hits[0].ID != musya.ID || hits[1].Visits != 2 {
		t.Fatalf("latest first, with visit counts: %+v, %v", hits, err)
	}
	hits, _ = e.DB.SearchPatients(ctx, u.ClinicID, "ИВАНОВ", 10)
	if len(hits) != 1 || hits[0].ID != barsik.ID || hits[0].LastVisit == nil {
		t.Fatalf("by owner, any case: %+v", hits)
	}
	if hits, _ = e.DB.SearchPatients(ctx, u.ClinicID, "100%", 10); len(hits) != 0 {
		t.Fatalf("wildcards are text: %+v", hits)
	}
	if hits, _ = e.DB.SearchPatients(ctx, store.NewID(), "", 10); len(hits) != 0 {
		t.Fatalf("another clinic sees %+v", hits)
	}
}

func TestSetPatientOnAppointment(t *testing.T) {
	e := storetest.New(t)
	u, other := e.AddUser(t, "anna"), e.AddUser(t, "boris")
	p, _ := e.DB.CreatePatient(ctx, store.Patient{ClinicID: u.ClinicID, Name: "Муся"})
	id := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())

	if err := e.DB.SetPatient(ctx, id, other.ID, &p.ID, false, nil, nil, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign appointment: %v", err)
	}
	if err := e.DB.SetPatient(ctx, id, u.ID, &p.ID, true, nil, json.RawMessage(`{"name":"Муся"}`), json.RawMessage(`{"items":[]}`)); err != nil {
		t.Fatal(err)
	}
	a, _ := e.DB.Appointment(ctx, id, u.ID)
	if a.PatientID == nil || *a.PatientID != p.ID || !a.HistoryOff {
		t.Fatalf("link: %+v", a)
	}
	sameJSON(t, a.Patient, `{"name":"Муся"}`)
	sameJSON(t, a.History, `{"items":[]}`)

	// The list shows the link but never loads the snapshot or the history.
	list, err := e.DB.ListAppointments(ctx, u.ID, time.Time{}, 10)
	if err != nil || len(list) != 1 || list[0].PatientID == nil || list[0].Patient != nil || list[0].History != nil {
		t.Fatalf("list: %+v, %v", list, err)
	}

	if err := e.DB.SetPatient(ctx, id, u.ID, nil, false, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	a, _ = e.DB.Appointment(ctx, id, u.ID)
	if a.PatientID != nil || len(a.Patient) != 0 || len(a.History) != 0 || a.HistoryOff {
		t.Fatalf("unlink: %+v", a)
	}
}

func TestPatientAppointmentsAreHistory(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	p, _ := e.DB.CreatePatient(ctx, store.Patient{ClinicID: u.ClinicID, Name: "Муся"})
	now := time.Now()
	old := addPatientAppt(t, e, u, &p.ID, store.StatusQueued, now.Add(-72*time.Hour))
	mid := addPatientAppt(t, e, u, &p.ID, store.StatusQueued, now.Add(-48*time.Hour))
	cur := addPatientAppt(t, e, u, &p.ID, store.StatusQueued, now)
	for _, id := range []string{old, mid, cur} {
		if err := e.DB.FinishCard(ctx, id, json.RawMessage(`{"template":"vet_appointment","sections":[]}`)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := e.DB.PatientAppointments(ctx, p.ID, now, 5)
	if err != nil || len(got) != 2 || got[0].ID != mid || got[1].ID != old {
		t.Fatalf("earlier ones, newest first: %+v, %v", got, err)
	}
	if len(got[0].Card) == 0 || got[0].Transcript != nil {
		t.Fatal("only the card is read")
	}
}

func TestAdoptPatient(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	first := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	p, err := e.DB.AdoptPatient(ctx, first, u.ClinicID, store.Patient{Name: "Барсик", OwnerName: "Иванова", Species: "кот"})
	if err != nil || p.Name != "Барсик" {
		t.Fatalf("adopt: %+v, %v", p, err)
	}
	if _, err := e.DB.AdoptPatient(ctx, first, u.ClinicID, store.Patient{Name: "Другой"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an appointment with a patient is left alone: %v", err)
	}

	// The same name and owner is the same patient.
	second := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	again, err := e.DB.AdoptPatient(ctx, second, u.ClinicID, store.Patient{Name: "барсик", OwnerName: "иванова"})
	if err != nil || again.ID != p.ID {
		t.Fatalf("same pet: %+v, %v", again, err)
	}
	// A name without an owner proves nothing: it makes a new patient.
	third := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	other, err := e.DB.AdoptPatient(ctx, third, u.ClinicID, store.Patient{Name: "Барсик"})
	if err != nil || other.ID == p.ID {
		t.Fatalf("name alone: %+v, %v", other, err)
	}
	// No pet name, nothing to adopt.
	fourth := addPatientAppt(t, e, u, nil, store.StatusDone, time.Now())
	if _, err := e.DB.AdoptPatient(ctx, fourth, u.ClinicID, store.Patient{OwnerName: "Иванова"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("no name: %v", err)
	}
}

func TestSamePetIDInTwoVetManagerAccountsAreTwoPatients(t *testing.T) {
	e := storetest.New(t)
	pet := int64(5)
	a, err := e.DB.UpsertPatientByVMPet(ctx, store.Patient{ClinicID: e.Clinic.ID, Name: "Муся", VMPetID: &pet, VMDomain: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.DB.UpsertPatientByVMPet(ctx, store.Patient{ClinicID: e.Clinic.ID, Name: "Рекс", VMPetID: &pet, VMDomain: "beta"})
	if err != nil || a.ID == b.ID {
		t.Fatalf("pet ids repeat between accounts: %+v %+v %v", a, b, err)
	}
	got, err := e.DB.PatientByVMPet(ctx, e.Clinic.ID, "beta", 5)
	if err != nil || got.Name != "Рекс" {
		t.Fatalf("by account: %+v %v", got, err)
	}
}

func TestUserIntegrationIsKeptPerDoctor(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "ivanova")
	if _, err := e.DB.UserIntegration(ctx, u.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	in := store.Integration{UserID: u.ID, Kind: store.KindVetManager, Domain: "mine", APIKeyEnc: []byte("sealed")}
	if err := e.DB.UpsertUserIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := e.DB.UserIntegration(ctx, u.ID)
	if err != nil || got.Domain != "mine" || !got.Enabled {
		t.Fatalf("saved: %+v %v", got, err)
	}
	if err := e.DB.DisableUserIntegration(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.UserIntegration(ctx, u.ID)
	if got.Enabled || len(got.APIKeyEnc) != 0 {
		t.Fatalf("the key must be forgotten: %+v", got)
	}
}
