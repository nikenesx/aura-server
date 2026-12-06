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

	"github.com/nikenesx/aura-server/internal/secretbox"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

const vmKey = "good-key"

// fakeVM is a VetManager with one doctor (7), one visit of theirs (101), one
// visit of another doctor (200) and a cat called Муся.
type fakeVM struct {
	srv  *httptest.Server
	down atomic.Bool
	hits atomic.Int32
}

func newFakeVM(t *testing.T) *fakeVM {
	t.Helper()
	f := &fakeVM{}
	pet := `{"id":55,"alias":"Муся","birthday":"2020-05-01","sex":"female","weight":"4.5000000000","owner_id":9,
		"breed_data":{"title":"Британская"},"pet_type_data":{"title":"Кошка"}}`
	client := `{"id":9,"last_name":"Иванова","first_name":"Анна","middle_name":"Петровна","cell_phone":"+70000000000"}`
	admission := func(id, user int, status string) string {
		return `{"id":` + itoa(id) + `,"admission_date":"2026-12-06 10:30:00","admission_length":"00:30:00","status":"` + status +
			`","user_id":` + itoa(user) + `,"patient_id":55,"client_id":9,"description":"<p>Рвота</p>","pet":` + pet + `,"client":` + client + `}`
	}
	envelope := func(entity, body string) string {
		return `{"success":true,"data":{"totalCount":1,"` + entity + `":` + body + `}}`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/admission", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"totalCount":2,"admission":[` + admission(101, 7, "accepted") + `,` + admission(102, 7, "deleted") + `]}}`))
	})
	mux.HandleFunc("/rest/api/admission/101", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(envelope("admission", admission(101, 7, "accepted"))))
	})
	mux.HandleFunc("/rest/api/admission/200", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(envelope("admission", admission(200, 8, "accepted"))))
	})
	mux.HandleFunc("/rest/api/pet/55", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(envelope("pet", `{"id":55,"alias":"Муся","birthday":"2020-05-01","sex":"female","weight":"4.5000000000","owner_id":9,
			"breed":{"title":"Британская"},"type":{"title":"Кошка"},"owner":`+client+`}`)))
	})
	mux.HandleFunc("/rest/api/client/clientsSearchData", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"client":[{"client_id":9,"last_name":"Иванова","first_name":"Анна","middle_name":"Петровна",
			"pets":[{"pet_id":55,"alias":"Муся","birthday":"2020-05-01","sex":"female","breed":"Британская","pet_type_title":"Кошка"}]}]}}`))
	})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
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

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

type staticHost string

func (h staticHost) Resolve(context.Context, string) (string, error) { return string(h), nil }

// newVMAPI is an API whose clinic is connected to the fake VetManager and whose
// "admin" is linked to VetManager doctor 7.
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
	admin, err := a.db.UserByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	doctor := int64(7)
	if err := a.db.SetVMUser(context.Background(), admin.ID, &doctor); err != nil {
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

func TestVetManagerIsOffWhenNotConnected(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	code, out := a.getJSON(token, "/v1/vetmanager/status")
	if code != http.StatusOK || out["connected"] != false || out["linked"] != false {
		t.Fatalf("status: %d %v", code, out)
	}
	if code, _ := a.getJSON(token, "/v1/vetmanager/schedule"); code != http.StatusConflict {
		t.Fatalf("schedule: %d", code)
	}
	// A recording that names a patient cannot be linked, and says why instead of dropping the link silently.
	code, out = a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"vm_patient_id":55}`)
	if code != http.StatusConflict {
		t.Fatalf("link without a connection: %d %v", code, out)
	}
	if code, _ := a.getJSON("", "/v1/vetmanager/status"); code != http.StatusUnauthorized {
		t.Fatalf("the integration needs a login: %d", code)
	}
}

func TestVetManagerSchedule(t *testing.T) {
	a, _, token := newVMAPI(t)

	code, out := a.getJSON(token, "/v1/vetmanager/status")
	if code != http.StatusOK || out["connected"] != true || out["linked"] != true {
		t.Fatalf("status: %d %v", code, out)
	}

	code, out = a.getJSON(token, "/v1/vetmanager/schedule?date=2026-12-06")
	if code != http.StatusOK || out["date"] != "2026-12-06" {
		t.Fatalf("schedule: %d %v", code, out)
	}
	items := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("the deleted visit must not be listed: %v", items)
	}
	it := items[0].(map[string]any)
	pat := it["patient"].(map[string]any)
	if it["admission_id"] != float64(101) || it["duration_min"] != float64(30) || it["description"] != "Рвота" || it["appointment_id"] != nil {
		t.Fatalf("item: %v", it)
	}
	if pat["name"] != "Муся" || pat["species"] != "Кошка" || pat["breed"] != "Британская" || pat["sex"] != "Ж" ||
		pat["owner_name"] != "Иванова Анна Петровна" || pat["age"] == "" || pat["weight_kg"] != 4.5 {
		t.Fatalf("patient: %v", pat)
	}
	for _, secret := range []string{"cell_phone", "+7000", "balance"} {
		raw, _ := json.Marshal(out)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the answer leaks %q: %s", secret, raw)
		}
	}
	if code, _ := a.getJSON(token, "/v1/vetmanager/schedule?date=yesterday"); code != http.StatusBadRequest {
		t.Fatalf("bad date: %d", code)
	}
}

func TestVetManagerScheduleNeedsALinkedDoctor(t *testing.T) {
	a, _, _ := newVMAPI(t)
	a.addDoctor("bob", "bob password 1")
	token, code := a.login("bob", "bob password 1")
	if code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	if code, out := a.getJSON(token, "/v1/vetmanager/schedule"); code != http.StatusConflict || out["error"] != "your account is not linked to vetmanager" {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := a.getJSON(token, "/v1/vetmanager/status"); code != http.StatusOK || out["connected"] != true || out["linked"] != false {
		t.Fatalf("%d %v", code, out)
	}
}

func TestVetManagerRecordingLinkedToAVisit(t *testing.T) {
	a, _, token := newVMAPI(t)

	code, out := a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"vm_admission_id":101}`)
	if code != http.StatusCreated || out["patient_linked"] != true {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["id"].(string)

	_, detail := a.getJSON(token, "/v1/appointments/"+id)
	if detail["vm_admission_id"] != float64(101) || detail["vm_patient_id"] != float64(55) {
		t.Fatalf("detail ids: %v", detail)
	}
	patient := detail["patient"].(map[string]any)
	if patient["name"] != "Муся" || patient["owner_name"] != "Иванова Анна Петровна" || patient["birthday"] != "2020-05-01" {
		t.Fatalf("snapshot: %v", patient)
	}
	if _, has := patient["cell_phone"]; has {
		t.Fatal("the snapshot must not hold phones")
	}

	// The visit now shows its recording; an unfinished upload does not count, so finish it.
	if _, out := a.getJSON(token, "/v1/vetmanager/schedule?date=2026-12-06"); out["items"].([]any)[0].(map[string]any)["appointment_id"] != nil {
		t.Fatal("an unfinished upload is not a recording yet")
	}
	if !contains(a.auditActions(), "upload_create") {
		t.Fatalf("audit: %v", a.auditActions())
	}
}

func TestVetManagerRefusesAnotherDoctorsVisitAndUnknownPatients(t *testing.T) {
	a, _, token := newVMAPI(t)
	if code, _ := a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"vm_admission_id":200}`); code != http.StatusForbidden {
		t.Fatalf("another doctor's visit: %d", code)
	}
	if code, _ := a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"vm_patient_id":999}`); code != http.StatusNotFound {
		t.Fatalf("unknown patient: %d", code)
	}
	_, list := a.getJSON(token, "/v1/appointments")
	if len(list["items"].([]any)) != 0 {
		t.Fatalf("a refused link must not leave a recording behind: %v", list)
	}
}

func TestVetManagerDownDoesNotBlockRecording(t *testing.T) {
	a, fake, token := newVMAPI(t)
	fake.down.Store(true)
	code, out := a.sendJSON(http.MethodPost, token, "/v1/appointments", `{"filename":"a.wav","size_bytes":10,"vm_patient_id":55}`)
	if code != http.StatusCreated || out["patient_linked"] != false {
		t.Fatalf("create while VetManager is down: %d %v", code, out)
	}
	if code, _ := a.getJSON(token, "/v1/vetmanager/schedule?date=2026-12-06"); code != http.StatusServiceUnavailable {
		t.Fatalf("the schedule says it is unavailable: %d", code)
	}
	// The recording can be linked later.
	fake.down.Store(false)
	id := out["id"].(string)
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+id+"/patient", `{"vm_patient_id":55}`)
	if code != http.StatusOK || out["patient"].(map[string]any)["name"] != "Муся" {
		t.Fatalf("link later: %d %v", code, out)
	}
}

func TestVetManagerLinkingAFinishedCardFixesItsHeader(t *testing.T) {
	a, _, token := newVMAPI(t)
	resp, data := a.upload(token, "a.wav", "audio")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("upload: %d %s", resp.StatusCode, data)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	a.waitDone(token, created.ID)

	code, out := a.sendJSON(http.MethodPut, token, "/v1/appointments/"+created.ID+"/patient", `{"vm_admission_id":101}`)
	if code != http.StatusOK || out["card_updated"] != true {
		t.Fatalf("link: %d %v", code, out)
	}
	_, detail := a.getJSON(token, "/v1/appointments/"+created.ID)
	fields := map[string]map[string]any{}
	for _, s := range detail["card"].(map[string]any)["sections"].([]any) {
		for _, f := range s.(map[string]any)["fields"].([]any) {
			fm := f.(map[string]any)
			fields[fm["key"].(string)] = fm
		}
	}
	if fields["owner_name"]["value"] != "Иванова Анна Петровна" || fields["owner_name"]["origin"] != "vetmanager" {
		t.Fatalf("owner_name: %v", fields["owner_name"])
	}
	if fields["pet_name"]["value"] != "Муся" || fields["species"]["value"] != "Кошка" || fields["sex"]["value"] != "Ж" {
		t.Fatalf("header: %v", fields)
	}
	if !strings.Contains(detail["card"].(map[string]any)["text"].(string), "Иванова Анна Петровна") {
		t.Fatalf("the printed text must carry the header: %v", detail["card"])
	}
	if got := a.auditActions(); !contains(got, "patient_link") {
		t.Fatalf("audit: %v", got)
	}

	// Unlinking forgets the patient but leaves the card as it is.
	code, out = a.sendJSON(http.MethodPut, token, "/v1/appointments/"+created.ID+"/patient", `{}`)
	if code != http.StatusOK || out["patient"] != nil {
		t.Fatalf("unlink: %d %v", code, out)
	}
	_, detail = a.getJSON(token, "/v1/appointments/"+created.ID)
	if detail["vm_patient_id"] != nil || detail["patient"] != nil {
		t.Fatalf("after unlink: %v", detail)
	}
}

func TestVetManagerLinkLeavesAnEditedCardAlone(t *testing.T) {
	a, _, token := newVMAPI(t)
	_, data := a.upload(token, "a.wav", "audio")
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	done := a.waitDone(token, created.ID)

	edit, _ := json.Marshal(map[string]any{"sections": []any{map[string]any{"fields": []any{
		map[string]any{"key": "pet_name", "value": "Мурка"},
	}}}})
	if resp, body := a.do(http.MethodPut, "/v1/appointments/"+created.ID+"/card", token, bytes.NewReader(edit),
		map[string]string{"Content-Type": "application/json"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit: %d %s", resp.StatusCode, body)
	}
	_ = done
	code, out := a.sendJSON(http.MethodPut, token, "/v1/appointments/"+created.ID+"/patient", `{"vm_patient_id":55}`)
	if code != http.StatusOK || out["card_updated"] != false {
		t.Fatalf("an edited card must not be overwritten: %d %v", code, out)
	}
	_, detail := a.getJSON(token, "/v1/appointments/"+created.ID)
	raw, _ := json.Marshal(detail["card"])
	if !strings.Contains(string(raw), "Мурка") {
		t.Fatalf("the doctor's edit is gone: %s", raw)
	}
	if detail["vm_patient_id"] != float64(55) {
		t.Fatalf("the link itself is still made: %v", detail["vm_patient_id"])
	}
}

func TestVetManagerSearchAndPatient(t *testing.T) {
	a, _, token := newVMAPI(t)
	code, out := a.getJSON(token, "/v1/vetmanager/patients?query=Иванова")
	if code != http.StatusOK || len(out["items"].([]any)) != 1 {
		t.Fatalf("search: %d %v", code, out)
	}
	if p := out["items"].([]any)[0].(map[string]any)["patient"].(map[string]any); p["id"] != float64(55) || p["name"] != "Муся" {
		t.Fatalf("found: %v", p)
	}
	if code, _ := a.getJSON(token, "/v1/vetmanager/patients?query=и"); code != http.StatusBadRequest {
		t.Fatalf("short query: %d", code)
	}

	code, out = a.getJSON(token, "/v1/vetmanager/patients/55")
	if code != http.StatusOK || out["patient"].(map[string]any)["owner_name"] != "Иванова Анна Петровна" {
		t.Fatalf("patient: %d %v", code, out)
	}
	if code, _ := a.getJSON(token, "/v1/vetmanager/patients/999"); code != http.StatusNotFound {
		t.Fatalf("unknown patient: %d", code)
	}
	if code, _ := a.getJSON(token, "/v1/vetmanager/patients/abc"); code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", code)
	}

	actions := a.auditActions()
	if !contains(actions, "vetmanager_search") || !contains(actions, "vetmanager_patient_view") {
		t.Fatalf("reading a patient's record must be audited: %v", actions)
	}
	// The search words must not be written to the audit log.
	var details string
	err := a.env.Admin(t).QueryRow(context.Background(),
		`SELECT coalesce(string_agg(details::text, ' '), '') FROM aura.audit_log WHERE action = 'vetmanager_search'`).Scan(&details)
	if err != nil || strings.Contains(details, "Иванова") {
		t.Fatalf("audit details %q (%v)", details, err)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
