package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

const vmKey = "good-key"

// fakeVM is a VetManager with one cat, Муся (55), who has two medical cards.
type fakeVM struct {
	srv  *httptest.Server
	down atomic.Bool
}

func newFakeVM(t *testing.T) *fakeVM {
	t.Helper()
	f := &fakeVM{}
	client := `{"id":9,"last_name":"Иванова","first_name":"Анна","middle_name":"Петровна","cell_phone":"+70000000000"}`
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/pet/55", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"totalCount":1,"pet":{"id":55,"alias":"Муся","birthday":"2020-05-01","sex":"female","weight":"4.5","owner_id":9,
			"breed":{"title":"Британская"},"type":{"title":"Кошка"},"owner":` + client + `}}}`))
	})
	mux.HandleFunc("/rest/api/client/clientsSearchData", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"client":[{"client_id":9,"last_name":"Иванова","first_name":"Анна","middle_name":"Петровна",
			"pets":[{"pet_id":55,"alias":"Муся","birthday":"2020-05-01","sex":"female","breed":"Британская","pet_type_title":"Кошка"}]}]}}`))
	})
	mux.HandleFunc("/rest/api/MedicalCards", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"totalCount":2,"medicalcards":[
			{"id":1,"date_create":"2026-03-01 10:00:00","description":"<p>Плановый осмотр</p>","diagnos_text":"Здорова","weight":"4.1"},
			{"id":2,"date_create":"2026-09-10 10:00:00","description":"Рвота","diagnos_text":"Гастрит","recomendation":"Диета"}]}}`))
	})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("X-REST-API-KEY") != vmKey {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

type staticHost string

func (h staticHost) Resolve(context.Context, string) (string, error) { return string(h), nil }

// newVMAPI is an API whose clinic is connected to the fake VetManager.
func newVMAPI(t *testing.T) (*api, *fakeVM, string) {
	t.Helper()
	fake := newFakeVM(t)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	a := newAPIWith(t, 1<<20, func(db *store.DB) *vetmanager.Registry {
		reg := vetmanager.NewRegistry(db, box)
		reg.SetResolver(staticHost(fake.srv.URL))
		return reg
	})
	sealed, _ := box.Seal([]byte(vmKey))
	err = a.db.UpsertIntegration(context.Background(), store.Integration{
		ClinicID: a.clinicID, Kind: store.KindVetManager, Domain: "clinic", APIKeyEnc: sealed,
	})
	if err != nil {
		t.Fatal(err)
	}
	token, code := a.login("admin", testPassword)
	if code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	return a, fake, token
}

func (a *api) getJSON(token, path string) (int, map[string]any) {
	a.t.Helper()
	resp, data := a.do(http.MethodGet, path, token, nil, nil)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func (a *api) sendJSON(method, token, path, body string) (int, map[string]any) {
	a.t.Helper()
	resp, data := a.do(method, path, token, strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

// recorded uploads a recording and waits for its card.
func (a *api) recorded(token string) string {
	a.t.Helper()
	resp, data := a.upload(token, "a.wav", "audio")
	if resp.StatusCode != http.StatusAccepted {
		a.t.Fatalf("upload: %d %s", resp.StatusCode, data)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	a.waitDone(token, created.ID)
	return created.ID
}

func (a *api) lastPatient() *card.Patient {
	p, _ := a.cards.patient.Load().(*card.Patient)
	return p
}

func TestANewPatientBecomesFindableAfterTheirFirstCard(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	id := a.recorded(token)

	// The card named the cat, so the recording now has a patient of its own.
	_, detail := a.getJSON(token, "/v1/appointments/"+id)
	if detail["patient_id"] == nil || detail["use_history"] != true {
		t.Fatalf("detail: %v", detail)
	}
	code, out := a.getJSON(token, "/v1/patients?query=мус")
	items, _ := out["items"].([]any)
	if code != http.StatusOK || len(items) != 1 {
		t.Fatalf("search: %d %v", code, out)
	}
	hit := items[0].(map[string]any)
	if hit["id"] != detail["patient_id"] || hit["name"] != "Муся" || hit["visits"] != float64(1) || hit["last_visit_at"] == nil {
		t.Fatalf("hit: %v", hit)
	}
	if _, has := out["vetmanager"]; has {
		t.Fatalf("no VetManager, nothing to report: %v", out)
	}
	if code, out := a.getJSON(token, "/v1/patients?query=барсик"); code != http.StatusOK || len(out["items"].([]any)) != 0 {
		t.Fatalf("no such patient: %d %v", code, out)
	}
	if code, _ := a.getJSON("", "/v1/patients"); code != http.StatusUnauthorized {
		t.Fatalf("patients need a login: %d", code)
	}
}

func TestChoosingAPatientGivesTheCardTheirHistory(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	first := a.recorded(token)
	_, d := a.getJSON(token, "/v1/appointments/"+first)
	patientID := d["patient_id"].(string)

	second := a.recorded(token)
	if p := a.lastPatient(); p != nil {
		t.Fatalf("an appointment with nobody chosen goes without history: %+v", p)
	}

	code, out := a.sendJSON(http.MethodPut, token, "/v1/appointments/"+second+"/patient", `{"id":"`+patientID+`"}`)
	if code != http.StatusOK || out["card_regenerating"] != true || out["use_history"] != true {
		t.Fatalf("choose: %d %v", code, out)
	}
	items := out["history"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["appointment_id"] != first {
		t.Fatalf("history: %v", out["history"])
	}
	a.waitDone(token, second)
	p := a.lastPatient()
	if p == nil || p.History == nil || len(p.History.Items) != 1 || p.History.Items[0].AppointmentID != first {
		t.Fatalf("the card was made without the history: %+v", p)
	}
	_, detail := a.getJSON(token, "/v1/appointments/"+second)
	if detail["patient_id"] != patientID || detail["history"] == nil {
		t.Fatalf("detail: %v", detail)
	}

	// Switched off: the same patient, no history, a new card.
	before := a.cards.calls.Load()
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+second+"/patient", `{"id":"`+patientID+`","use_history":false}`)
	if code != http.StatusOK || out["use_history"] != false || out["history"] != nil || out["card_regenerating"] != true {
		t.Fatalf("switch off: %d %v", code, out)
	}
	a.waitDone(token, second)
	if a.cards.calls.Load() != before+1 {
		t.Fatalf("one new card expected, calls %d -> %d", before, a.cards.calls.Load())
	}
	if p := a.lastPatient(); p == nil || p.History != nil || p.Name != "Муся" {
		t.Fatalf("the header stays, the history goes: %+v", p)
	}

	// The same choice again changes nothing: no new card.
	before = a.cards.calls.Load()
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+second+"/patient", `{"id":"`+patientID+`","use_history":false}`)
	if code != http.StatusOK || out["card_regenerating"] != false {
		t.Fatalf("no change: %d %v", code, out)
	}
	if a.cards.calls.Load() != before {
		t.Fatal("a card was made for nothing")
	}
}

func TestAnEditedCardIsNotRegeneratedByAPatientChange(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	first := a.recorded(token)
	_, d := a.getJSON(token, "/v1/appointments/"+first)
	second := a.recorded(token)

	edit, _ := json.Marshal(map[string]any{"sections": []any{map[string]any{"fields": []any{
		map[string]any{"key": "pet_name", "value": "Мурка"},
	}}}})
	if resp, body := a.do(http.MethodPut, "/v1/appointments/"+second+"/card", token, bytes.NewReader(edit),
		map[string]string{"Content-Type": "application/json"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit: %d %s", resp.StatusCode, body)
	}
	before := a.cards.calls.Load()
	code, out := a.sendJSON(http.MethodPut, token, "/v1/appointments/"+second+"/patient", `{"id":"`+d["patient_id"].(string)+`"}`)
	if code != http.StatusOK || out["card_regenerating"] != false {
		t.Fatalf("%d %v", code, out)
	}
	_, detail := a.getJSON(token, "/v1/appointments/"+second)
	if raw, _ := json.Marshal(detail["card"]); !strings.Contains(string(raw), "Мурка") || a.cards.calls.Load() != before {
		t.Fatalf("the doctor's edit must stay: %s", raw)
	}
	if detail["patient_id"] != d["patient_id"] {
		t.Fatalf("the patient itself is still set: %v", detail["patient_id"])
	}

	// No patient: nobody to give history; and the patient can be taken away.
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+second+"/patient", `{}`)
	if code != http.StatusOK || out["patient"] != nil || out["patient_id"] != nil {
		t.Fatalf("remove: %d %v", code, out)
	}
	_, detail = a.getJSON(token, "/v1/appointments/"+second)
	if detail["patient_id"] != nil || detail["patient"] != nil || detail["history"] != nil {
		t.Fatalf("after removing: %v", detail)
	}
}

func TestPatientErrors(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	id := a.recorded(token)
	for _, body := range []string{`{"id":"` + store.NewID() + `"}`, `{"id":"not-a-uuid"}`, `{"vm_pet_id":55}`} {
		code, out := a.sendJSON(http.MethodPut, token, "/v1/appointments/"+id+"/patient", body)
		if code != http.StatusNotFound || out["code"] != "patient_not_found" {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	code, out := a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"patient":{"id":"`+store.NewID()+`"}}`)
	if code != http.StatusNotFound || out["code"] != "patient_not_found" {
		t.Fatalf("create with an unknown patient: %d %v", code, out)
	}
	_, list := a.getJSON(token, "/v1/appointments")
	if len(list["items"].([]any)) != 1 {
		t.Fatalf("a refused request must not leave a recording behind: %v", list)
	}

	// Another clinic's patient is not found, even by id.
	other, err := a.db.CreateClinic(context.Background(), "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := a.db.CreatePatient(context.Background(), store.Patient{ClinicID: other.ID, Name: "Чужой"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := a.sendJSON(http.MethodPut, token, "/v1/appointments/"+id+"/patient", `{"id":"`+foreign.ID+`"}`); code != http.StatusNotFound {
		t.Fatalf("another clinic's patient: %d", code)
	}
}

func TestRecordingStartedWithAPatient(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	p, err := a.db.CreatePatient(context.Background(), store.Patient{ClinicID: a.clinicID, Name: "Барсик", OwnerName: "Петров"})
	if err != nil {
		t.Fatal(err)
	}
	code, out := a.sendJSON(http.MethodPost, token, "/v1/appointments",
		`{"filename":"a.wav","size_bytes":10,"patient":{"id":"`+p.ID+`"},"use_history":false}`)
	if code != http.StatusCreated || out["patient_linked"] != true {
		t.Fatalf("create: %d %v", code, out)
	}
	_, detail := a.getJSON(token, "/v1/appointments/"+out["id"].(string))
	snap := detail["patient"].(map[string]any)
	if detail["patient_id"] != p.ID || detail["use_history"] != false || snap["name"] != "Барсик" || snap["owner_name"] != "Петров" {
		t.Fatalf("detail: %v", detail)
	}
	// "New" is a null patient and says nothing about linking.
	code, out = a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"patient":null}`)
	if _, has := out["patient_linked"]; code != http.StatusCreated || has {
		t.Fatalf("new patient: %d %v", code, out)
	}
}

func TestVetManagerPatientsJoinTheSearchAndTheirHistory(t *testing.T) {
	a, fake, token := newVMAPI(t)

	code, out := a.getJSON(token, "/v1/patients?query=Иванова")
	items, _ := out["items"].([]any)
	if code != http.StatusOK || len(items) != 1 {
		t.Fatalf("search: %d %v", code, out)
	}
	hit := items[0].(map[string]any)
	if hit["vm_pet_id"] != float64(55) || hit["id"] != nil || hit["name"] != "Муся" || hit["owner_name"] != "Иванова Анна Петровна" {
		t.Fatalf("hit: %v", hit)
	}
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), "+7000") || strings.Contains(string(raw), "cell_phone") {
		t.Fatalf("the answer leaks a phone: %s", raw)
	}

	// Picking the VetManager pet makes it the clinic's patient, once.
	pick := `{"filename":"a.wav","size_bytes":10,"patient":{"vm_pet_id":55}}`
	code, created := a.sendJSON(http.MethodPost, token, "/v1/appointments", pick)
	if code != http.StatusCreated || created["patient_linked"] != true {
		t.Fatalf("create: %d %v", code, created)
	}
	_, again := a.sendJSON(http.MethodPost, token, "/v1/appointments", pick)
	_, d1 := a.getJSON(token, "/v1/appointments/"+created["id"].(string))
	_, d2 := a.getJSON(token, "/v1/appointments/"+again["id"].(string))
	if d1["patient_id"] == nil || d1["patient_id"] != d2["patient_id"] {
		t.Fatalf("one patient for one pet: %v / %v", d1["patient_id"], d2["patient_id"])
	}
	snap := d1["patient"].(map[string]any)
	if snap["name"] != "Муся" || snap["species"] != "Кошка" || snap["birthday"] != "2020-05-01" {
		t.Fatalf("snapshot: %v", snap)
	}

	// The pet is the clinic's patient now: found once, not twice.
	_, out = a.getJSON(token, "/v1/patients?query=Иванова")
	items = out["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != d1["patient_id"] {
		t.Fatalf("search after picking: %v", out)
	}

	// A finished recording of that patient is made with VetManager's medical cards.
	recorded := a.recorded(token)
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+recorded+"/patient", `{"vm_pet_id":55}`)
	if code != http.StatusOK {
		t.Fatalf("choose: %d %v", code, out)
	}
	hist := out["history"].(map[string]any)["items"].([]any)
	if len(hist) != 2 || hist[0].(map[string]any)["source"] != "vetmanager" || hist[0].(map[string]any)["diagnosis"] != "Гастрит" {
		t.Fatalf("history: %v", out["history"])
	}
	a.waitDone(token, recorded)
	if p := a.lastPatient(); p == nil || p.History == nil || len(p.History.Items) != 2 || p.History.Items[1].Weight != "4,1 кг" && p.History.Items[1].Weight != "4.1 кг" {
		t.Fatalf("the card generator's history: %+v", p)
	}

	// With VetManager down, a new recording still starts, and the search says why it is short.
	fake.down.Store(true)
	code, out = a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"patient":{"vm_pet_id":77}}`)
	if code != http.StatusCreated || out["patient_linked"] != false {
		t.Fatalf("create while VetManager is down: %d %v", code, out)
	}
	code, out = a.getJSON(token, "/v1/patients?query=Иванова")
	if code != http.StatusOK || out["vetmanager"] != "unavailable" || len(out["items"].([]any)) != 1 {
		t.Fatalf("search while VetManager is down: %d %v", code, out)
	}
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+recorded+"/patient", `{"vm_pet_id":77}`)
	if code != http.StatusServiceUnavailable || out["code"] != "vetmanager_unavailable" {
		t.Fatalf("choosing a pet only VetManager knows: %d %v", code, out)
	}

	// The audit log has the lookups, never the words searched for.
	var details string
	err := a.env.Admin(t).QueryRow(context.Background(),
		`SELECT coalesce(string_agg(details::text, ' '), '') FROM aura.audit_log WHERE action = 'patient_search'`).Scan(&details)
	if err != nil || details == "" || strings.Contains(details, "Иванова") {
		t.Fatalf("audit details %q (%v)", details, err)
	}
}
