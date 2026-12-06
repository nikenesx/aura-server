package store_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestIntegrationLifecycle(t *testing.T) {
	e := storetest.New(t)
	if _, err := e.DB.Integration(ctx, e.Clinic.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("no integration yet: %v", err)
	}
	in := store.Integration{ClinicID: e.Clinic.ID, Kind: store.KindVetManager, Domain: "demo-clinic", APIKeyEnc: []byte("sealed-1")}
	if err := e.DB.UpsertIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := e.DB.Integration(ctx, e.Clinic.ID)
	if err != nil || !got.Enabled || got.Domain != "demo-clinic" || got.TimeZone != "Europe/Moscow" || string(got.APIKeyEnc) != "sealed-1" {
		t.Fatalf("got %+v, %v", got, err)
	}

	in.Domain, in.APIKeyEnc = "other", []byte("sealed-2")
	if err := e.DB.UpsertIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.Integration(ctx, e.Clinic.ID)
	if got.Domain != "other" || string(got.APIKeyEnc) != "sealed-2" {
		t.Fatalf("upsert did not replace: %+v", got)
	}

	if err := e.DB.DisableIntegration(ctx, e.Clinic.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.Integration(ctx, e.Clinic.ID)
	if got.Enabled || len(got.APIKeyEnc) != 0 {
		t.Fatalf("disable must switch off and forget the key: %+v", got)
	}
	// Connecting again switches it back on.
	if err := e.DB.UpsertIntegration(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got, _ = e.DB.Integration(ctx, e.Clinic.ID); !got.Enabled {
		t.Fatal("upsert must switch the integration on")
	}
}

func TestIntegrationRejectsBadDomain(t *testing.T) {
	e := storetest.New(t)
	err := e.DB.UpsertIntegration(ctx, store.Integration{
		ClinicID: e.Clinic.ID, Kind: store.KindVetManager, Domain: "evil.example.com/x", APIKeyEnc: []byte("k"),
	})
	if err == nil {
		t.Fatal("a domain with dots or slashes must be refused")
	}
}

func TestVMUserLinkIsUniquePerClinic(t *testing.T) {
	e := storetest.New(t)
	a, b := e.AddUser(t, "anna"), e.AddUser(t, "boris")
	id := int64(7)
	if err := e.DB.SetVMUser(ctx, a.ID, &id); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.SetVMUser(ctx, b.ID, &id); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the same vm id on a second doctor: %v", err)
	}
	got, err := e.DB.UserByID(ctx, a.ID)
	if err != nil || got.VMUserID == nil || *got.VMUserID != 7 {
		t.Fatalf("got %+v, %v", got.VMUserID, err)
	}
	if err := e.DB.SetVMUser(ctx, a.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.SetVMUser(ctx, b.ID, &id); err != nil {
		t.Fatalf("the id is free after unlinking: %v", err)
	}
}

func TestPatientLinkOnAppointments(t *testing.T) {
	e := storetest.New(t)
	u, other := e.AddUser(t, "anna"), e.AddUser(t, "boris")
	adm, pet := int64(11), int64(22)
	id := store.NewID()
	err := e.DB.CreateAppointment(ctx, store.Appointment{
		ID: id, ClinicID: u.ClinicID, UserID: u.ID, Filename: "a.m4a", AudioKey: id + ".m4a", AudioBytes: 10,
		VMAdmissionID: &adm, VMPatientID: &pet, Patient: json.RawMessage(`{"name":"Муся"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.DB.Appointment(ctx, id, u.ID)
	if err != nil || a.VMAdmissionID == nil || *a.VMAdmissionID != 11 || *a.VMPatientID != 22 {
		t.Fatalf("got %+v, %v", a, err)
	}
	sameJSON(t, a.Patient, `{"name":"Муся"}`)

	// The list never loads the snapshot but does show the link.
	list, err := e.DB.ListAppointments(ctx, u.ID, time.Time{}, 10)
	if err != nil || len(list) != 1 || list[0].VMPatientID == nil || list[0].Patient != nil {
		t.Fatalf("list: %+v, %v", list, err)
	}

	// Another doctor cannot relink it.
	if err := e.DB.SetPatient(ctx, id, other.ID, nil, nil, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign appointment: %v", err)
	}
	newPet := int64(33)
	if err := e.DB.SetPatient(ctx, id, u.ID, nil, &newPet, json.RawMessage(`{"name":"Барсик"}`)); err != nil {
		t.Fatal(err)
	}
	a, _ = e.DB.Appointment(ctx, id, u.ID)
	if a.VMAdmissionID != nil || *a.VMPatientID != 33 {
		t.Fatalf("relink: %+v", a)
	}
	sameJSON(t, a.Patient, `{"name":"Барсик"}`)
	if err := e.DB.SetPatient(ctx, id, u.ID, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	a, _ = e.DB.Appointment(ctx, id, u.ID)
	if a.VMPatientID != nil || len(a.Patient) != 0 {
		t.Fatalf("unlink: %+v", a)
	}
}

func TestAppointmentsByAdmission(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "anna")
	adm := int64(5)
	add := func(status store.Status, upload string) string {
		id := store.NewID()
		err := e.DB.CreateAppointment(ctx, store.Appointment{
			ID: id, ClinicID: u.ClinicID, UserID: u.ID, Filename: "a.m4a", AudioKey: id + ".m4a", AudioBytes: 10,
			VMAdmissionID: &adm, Status: status, UploadID: upload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	add(store.StatusUploading, "up-1") // an unfinished upload does not count
	got, err := e.DB.AppointmentsByAdmission(ctx, u.ID, []int64{5, 6})
	if err != nil || len(got) != 0 {
		t.Fatalf("uploading only: %v, %v", got, err)
	}
	done := add(store.StatusQueued, "")
	got, err = e.DB.AppointmentsByAdmission(ctx, u.ID, []int64{5, 6})
	if err != nil || got[5] != done || len(got) != 1 {
		t.Fatalf("got %v, %v; want 5 → %s", got, err, done)
	}
	if got, _ := e.DB.AppointmentsByAdmission(ctx, store.NewID(), []int64{5}); len(got) != 0 {
		t.Fatalf("another doctor sees %v", got)
	}
}
