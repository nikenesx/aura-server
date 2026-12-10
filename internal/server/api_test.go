package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/nikenesx/aura-server/internal/admin"
	"github.com/nikenesx/aura-server/internal/appointments"
	"github.com/nikenesx/aura-server/internal/audio"
	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/jobs"
	"github.com/nikenesx/aura-server/internal/patients"
	"github.com/nikenesx/aura-server/internal/settings"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

func TestMain(m *testing.M) { os.Exit(storetest.Run(m)) }

// testPassword is the password of the "admin" doctor made by newAPI.
const testPassword = "correct horse 1"

type fakeRunner struct{}

func (fakeRunner) Transcribe(context.Context, string, string) (jobs.Result, error) {
	return jobs.Result{
		Text:     "Здравствуйте. Кошку зовут Муся.",
		Phrases:  []jobs.Phrase{{Text: "Здравствуйте.", Speaker: "speaker_0"}, {Text: "Кошку зовут Муся.", Speaker: "speaker_1"}},
		Duration: 3,
	}, nil
}

// fakeCards writes a card with only the pet's name and remembers who the last
// card was made for.
type fakeCards struct {
	patient atomic.Value // *card.Patient
	calls   atomic.Int32
}

func (*fakeCards) Roles(context.Context, []card.Line) (map[string]string, error) {
	return map[string]string{"speaker_0": card.RoleDoctor, "speaker_1": card.RoleOwner}, nil
}

func (f *fakeCards) Make(_ context.Context, _ []card.Line, _ map[string]string, p *card.Patient, _ func(float64)) (*card.Card, error) {
	f.patient.Store(p)
	f.calls.Add(1)
	return card.Decode([]byte(`{"template":"vet_appointment_v1","roles":{"speaker_0":"doctor","speaker_1":"owner"},
		"sections":[{"fields":[{"key":"pet_name","value":"Муся","sources":[1]}]}]}`))
}

type api struct {
	t        *testing.T
	url      string
	db       *store.DB
	mem      *audio.Memory
	env      *storetest.Env
	clinicID string
	handler  *appointments.Handler
	cards    *fakeCards
}

func newAPI(t *testing.T, maxUpload int64) *api {
	t.Helper()
	return newAPIWith(t, maxUpload, nil)
}

// newAPIWith builds the API; vm, when set, makes the VetManager registry (the
// default one has no key and so no clinic is connected).
func newAPIWith(t *testing.T, maxUpload int64, vm func(db *store.DB) *vetmanager.Registry) *api {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	env := storetest.New(t)
	db := env.DB
	rec := audio.NewMemory()
	authService, err := auth.NewService(db, time.Hour, auth.WithBcryptCost(bcrypt.MinCost))
	if err != nil {
		t.Fatal(err)
	}
	_, err = authService.CreateUser(ctx, auth.NewUser{
		ClinicID: env.Clinic.ID, Username: "admin", DisplayName: "Dr. Admin", Role: store.RoleOwner, Password: testPassword,
	})
	if err != nil {
		t.Fatal(err)
	}

	worker := jobs.NewWorker(db, rec, fakeRunner{})
	cards := &fakeCards{}
	worker.EnableCards(cards)
	worker.EnableReviews(db, fakeReviews{})
	if err := worker.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// The worker must stop before the database closes (cleanups run last-in first).
	t.Cleanup(worker.Wait)
	t.Cleanup(cancel)
	h := appointments.NewHandler(db, rec, worker)
	h.MaxUpload = maxUpload
	// Tiny parts keep the multipart tests short.
	h.PartSize = 4

	registry := vetmanager.NewRegistry(db, nil)
	if vm != nil {
		registry = vm(db)
	}
	patientsService := patients.NewService(db, registry)
	worker.EnablePatients(patientsService)
	h.Patients = patientsService
	srv := httptest.NewServer(NewRouter(&health.Handler{}, authService, h, patients.NewHandler(patientsService, db), settings.NewHandler(db),
		admin.NewHandler(testAdminToken, false, db)))
	t.Cleanup(srv.Close)
	return &api{t: t, url: srv.URL, db: db, mem: rec, env: env, clinicID: env.Clinic.ID, handler: h, cards: cards}
}

// addDoctor creates a second doctor in the same clinic.
func (a *api) addDoctor(username, password string) store.User {
	a.t.Helper()
	u, err := a.db.CreateUser(context.Background(), store.User{
		ClinicID: a.clinicID, Username: username, PasswordHash: mustHash(a.t, password), DisplayName: username, Role: store.RoleDoctor,
	})
	if err != nil {
		a.t.Fatal(err)
	}
	return u
}

// auditActions lists the audit log's actions in order.
func (a *api) auditActions() []string {
	a.t.Helper()
	rows, err := a.env.Admin(a.t).Query(context.Background(), `SELECT action FROM aura.audit_log ORDER BY id`)
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func (a *api) do(method, path, token string, body io.Reader, header map[string]string) (*http.Response, []byte) {
	a.t.Helper()
	req, err := http.NewRequest(method, a.url+path, body)
	if err != nil {
		a.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	// Redirects are part of the contract here (audio is a 302 to S3): do not follow them.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func (a *api) login(user, password string) (string, int) {
	a.t.Helper()
	body, _ := json.Marshal(map[string]string{"username": user, "password": password})
	resp, data := a.do(http.MethodPost, "/v1/auth/login", "", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(data, &out)
	return out.Token, resp.StatusCode
}

func (a *api) upload(token, name, content string) (*http.Response, []byte) {
	a.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", name)
	_, _ = part.Write([]byte(content))
	_ = mw.Close()
	return a.do(http.MethodPost, "/v1/appointments", token, &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
}

func (a *api) waitDone(token, id string) map[string]any {
	a.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, data := a.do(http.MethodGet, "/v1/appointments/"+id, token, nil, nil)
		var got map[string]any
		_ = json.Unmarshal(data, &got)
		if got["status"] == "done" && got["card"] != nil {
			return got
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("appointment not done: %s", data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAuthRequired(t *testing.T) {
	a := newAPI(t, 1<<20)
	if resp, _ := a.do(http.MethodGet, "/v1/appointments", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	if resp, _ := a.do(http.MethodGet, "/v1/appointments", "made-up", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	if _, code := a.login("admin", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", code)
	}
	if _, code := a.login("nobody", testPassword); code != http.StatusUnauthorized {
		t.Fatalf("unknown user: %d", code)
	}
	if resp, _ := a.do(http.MethodGet, "/health", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("health must stay public: %d", resp.StatusCode)
	}

	token, code := a.login("admin", testPassword)
	if code != http.StatusOK || token == "" {
		t.Fatalf("login: %d", code)
	}
	resp, data := a.do(http.MethodGet, "/v1/auth/me", token, nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"username":"admin"`) || !strings.Contains(string(data), `"role":"owner"`) || !strings.Contains(string(data), `"name":"Test clinic"`) {
		t.Fatalf("me: %d %s", resp.StatusCode, data)
	}

	if resp, _ := a.do(http.MethodPost, "/v1/auth/logout", token, nil, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if resp, _ := a.do(http.MethodGet, "/v1/auth/me", token, nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token must die on logout: %d", resp.StatusCode)
	}
}

func TestAppointmentFlow(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)

	resp, data := a.upload(token, "visit.m4a", "RIFF-audio-bytes")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("upload: %d %s", resp.StatusCode, data)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)

	got := a.waitDone(token, created.ID)
	if got["filename"] != "visit.m4a" || got["duration_sec"] != 3.0 || got["card_edited_at"] != nil {
		t.Fatalf("detail: %v", got)
	}
	if phrases := got["transcript"].(map[string]any)["phrases"].([]any); len(phrases) != 2 {
		t.Fatalf("transcript: %v", got["transcript"])
	}

	// History shows the pet from the card.
	_, data = a.do(http.MethodGet, "/v1/appointments", token, nil, nil)
	if !strings.Contains(string(data), `"pet_name":"Муся"`) {
		t.Fatalf("list: %s", data)
	}

	// The player is sent to S3, which answers Range requests itself.
	resp, _ = a.do(http.MethodGet, "/v1/appointments/"+created.ID+"/audio", token, nil, nil)
	if want := "https://s3.test/appointments/" + created.ID + "/source.m4a"; resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), want) {
		t.Fatalf("audio redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if obj, ok := a.mem.Object(audio.Key(created.ID, ".m4a")); !ok || string(obj) != "RIFF-audio-bytes" {
		t.Fatalf("legacy upload must land in S3: %q %v", obj, ok)
	}

	// The doctor edits the card; the edit sticks and re-renders the text.
	edit := `{"sections":[{"fields":[{"key":"pet_name","value":"Мурка","sources":[1]},{"key":"diagnosis","value":"Отит","sources":[99]}]}]}`
	resp, data = a.do(http.MethodPut, "/v1/appointments/"+created.ID+"/card", token, strings.NewReader(edit), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "Питомец: Мурка") || !strings.Contains(string(data), "Диагноз: Отит") {
		t.Fatalf("save card: %d %s", resp.StatusCode, data)
	}
	if strings.Contains(string(data), "99") {
		t.Fatalf("a source outside the transcript must be dropped: %s", data)
	}
	_, data = a.do(http.MethodGet, "/v1/appointments/"+created.ID, token, nil, nil)
	if !strings.Contains(string(data), "Мурка") || strings.Contains(string(data), `"card_edited_at":null`) {
		t.Fatalf("edit not stored: %s", data)
	}
	stored, _ := a.db.Appointment(context.Background(), created.ID, "")
	if !strings.Contains(string(stored.CardGenerated), "Муся") {
		t.Fatalf("the model's version must be kept: %s", stored.CardGenerated)
	}

	// Regenerating replaces the edit with a fresh draft.
	if resp, data := a.do(http.MethodPost, "/v1/appointments/"+created.ID+"/card/regenerate", token, nil, nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("regenerate: %d %s", resp.StatusCode, data)
	}
	got = a.waitDone(token, created.ID)
	if got["card_edited_at"] != nil {
		t.Fatalf("regenerated card should be the model's: %v", got)
	}
}

func TestDoctorsSeeOnlyTheirOwn(t *testing.T) {
	a := newAPI(t, 1<<20)
	admin, _ := a.login("admin", testPassword)
	_, data := a.upload(admin, "visit.wav", "RIFF")
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)

	a.addDoctor("vet2", "pw")
	other, code := a.login("vet2", "pw")
	if code != http.StatusOK {
		t.Fatalf("second doctor login: %d", code)
	}
	for _, path := range []string{"", "/audio"} {
		if resp, _ := a.do(http.MethodGet, "/v1/appointments/"+created.ID+path, other, nil, nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s by another doctor: %d", path, resp.StatusCode)
		}
	}
	base := "/v1/appointments/" + created.ID
	if resp, _ := a.do(http.MethodPut, base+"/card", other, strings.NewReader(`{"sections":[]}`), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("PUT card by another doctor: %d", resp.StatusCode)
	}
	if resp, _ := a.do(http.MethodPost, base+"/card/regenerate", other, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("regenerate by another doctor: %d", resp.StatusCode)
	}
	if _, data := a.do(http.MethodGet, "/v1/appointments", other, nil, nil); !strings.Contains(string(data), `"items":[]`) {
		t.Fatalf("another doctor's history: %s", data)
	}
}

func TestUploadLimits(t *testing.T) {
	a := newAPI(t, 8)
	token, _ := a.login("admin", testPassword)
	if resp, _ := a.upload(token, "big.wav", "123456789"); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d", resp.StatusCode)
	}
	if resp, _ := a.upload(token, "empty.wav", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty: %d", resp.StatusCode)
	}
	if _, data := a.do(http.MethodGet, "/v1/appointments", token, nil, nil); !strings.Contains(string(data), `"items":[]`) {
		t.Fatalf("rejected uploads must leave nothing behind: %s", data)
	}
}

// jsonDo sends v as JSON and decodes a JSON object answer into a map.
func (a *api) jsonDo(method, path, token string, v any) (int, map[string]any) {
	a.t.Helper()
	var body io.Reader
	if v != nil {
		raw, _ := json.Marshal(v)
		body = bytes.NewReader(raw)
	}
	resp, data := a.do(method, path, token, body, map[string]string{"Content-Type": "application/json"})
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

type startedUpload struct {
	id       string
	uploadID string
}

// startUpload begins a direct upload of a 10-byte m4a (3 parts of 4 bytes).
func (a *api) startUpload(token string) startedUpload {
	a.t.Helper()
	code, out := a.jsonDo(http.MethodPost, "/v1/appointments", token, map[string]any{"filename": "visit.m4a", "size_bytes": 10})
	if code != http.StatusCreated || out["part_count"] != 3.0 || out["part_size"] != 4.0 {
		a.t.Fatalf("create upload: %d %v", code, out)
	}
	id := out["id"].(string)
	row, err := a.db.Appointment(context.Background(), id, "")
	if err != nil || row.Status != store.StatusUploading || row.UploadID == "" {
		a.t.Fatalf("row: %+v %v", row, err)
	}
	return startedUpload{id: id, uploadID: row.UploadID}
}

func completeBody(etags ...string) map[string]any {
	parts := make([]map[string]any, len(etags))
	for i, e := range etags {
		parts[i] = map[string]any{"part_number": i + 1, "etag": e}
	}
	return map[string]any{"parts": parts}
}

func TestDirectUploadFlow(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	up := a.startUpload(token)
	base := "/v1/appointments/" + up.id

	// An unfinished upload stays out of the history and has no audio yet.
	if _, data := a.do(http.MethodGet, "/v1/appointments", token, nil, nil); !strings.Contains(string(data), `"items":[]`) {
		t.Fatalf("uploading appointments must be hidden: %s", data)
	}
	if resp, _ := a.do(http.MethodGet, base+"/audio", token, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("audio before upload: %d", resp.StatusCode)
	}

	code, out := a.jsonDo(http.MethodPost, base+"/upload/parts", token, map[string]any{"part_numbers": []int{1, 2, 3}})
	urls, _ := out["urls"].([]any)
	if code != http.StatusOK || len(urls) != 3 || out["expires_at"] == nil {
		t.Fatalf("parts: %d %v", code, out)
	}

	e1 := a.mem.PutPart(up.uploadID, 1, []byte("0123"))
	e2 := a.mem.PutPart(up.uploadID, 2, []byte("4567"))
	// Resuming: S3 reports what it already has.
	code, out = a.jsonDo(http.MethodGet, base+"/upload", token, nil)
	if got, _ := out["parts"].([]any); code != http.StatusOK || len(got) != 2 || out["part_count"] != 3.0 {
		t.Fatalf("state: %d %v", code, out)
	}
	e3 := a.mem.PutPart(up.uploadID, 3, []byte("89"))

	if code, out = a.jsonDo(http.MethodPost, base+"/upload/complete", token, completeBody(e1, e2, e3)); code != http.StatusAccepted {
		t.Fatalf("complete: %d %v", code, out)
	}
	// A retry after a lost answer is harmless.
	if code, _ = a.jsonDo(http.MethodPost, base+"/upload/complete", token, completeBody(e1, e2, e3)); code != http.StatusAccepted {
		t.Fatalf("second complete: %d", code)
	}

	got := a.waitDone(token, up.id)
	if got["filename"] != "visit.m4a" {
		t.Fatalf("detail: %v", got)
	}
	if obj, ok := a.mem.Object(audio.Key(up.id, ".m4a")); !ok || string(obj) != "0123456789" {
		t.Fatalf("object: %q %v", obj, ok)
	}
	if resp, _ := a.do(http.MethodGet, base+"/audio", token, nil, nil); resp.StatusCode != http.StatusFound {
		t.Fatalf("audio after upload: %d", resp.StatusCode)
	}
	// Once queued, the upload endpoints say so.
	if code, _ = a.jsonDo(http.MethodGet, base+"/upload", token, nil); code != http.StatusConflict {
		t.Fatalf("state after complete: %d", code)
	}
	if code, _ = a.jsonDo(http.MethodDelete, base+"/upload", token, nil); code != http.StatusConflict {
		t.Fatalf("cancel after complete: %d", code)
	}
}

func TestUploadSizeMismatchIsRejected(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	up := a.startUpload(token)
	e1 := a.mem.PutPart(up.uploadID, 1, []byte("0123"))
	e2 := a.mem.PutPart(up.uploadID, 2, []byte("4567"))
	e3 := a.mem.PutPart(up.uploadID, 3, []byte("8")) // one byte short of the declared 10

	code, _ := a.jsonDo(http.MethodPost, "/v1/appointments/"+up.id+"/upload/complete", token, completeBody(e1, e2, e3))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("size mismatch: %d", code)
	}
	if _, ok := a.mem.Object(audio.Key(up.id, ".m4a")); ok {
		t.Fatal("a mismatching object must be deleted")
	}
	if _, err := a.db.Appointment(context.Background(), up.id, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the row must be gone: %v", err)
	}
}

func TestUploadCancel(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	up := a.startUpload(token)
	if code, _ := a.jsonDo(http.MethodDelete, "/v1/appointments/"+up.id+"/upload", token, nil); code != http.StatusNoContent {
		t.Fatalf("cancel: %d", code)
	}
	if a.mem.OpenUploads() != 0 {
		t.Fatal("the S3 upload must be aborted")
	}
	if resp, _ := a.do(http.MethodGet, "/v1/appointments/"+up.id, token, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cancelled appointment: %d", resp.StatusCode)
	}
}

func TestUploadValidation(t *testing.T) {
	a := newAPI(t, 100)
	token, _ := a.login("admin", testPassword)
	for name, c := range map[string]struct {
		body map[string]any
		want int
	}{
		"bad extension": {map[string]any{"filename": "notes.txt", "size_bytes": 10}, http.StatusBadRequest},
		"no size":       {map[string]any{"filename": "a.wav", "size_bytes": 0}, http.StatusBadRequest},
		"too large":     {map[string]any{"filename": "a.wav", "size_bytes": 101}, http.StatusRequestEntityTooLarge},
	} {
		if code, _ := a.jsonDo(http.MethodPost, "/v1/appointments", token, c.body); code != c.want {
			t.Errorf("%s: got %d, want %d", name, code, c.want)
		}
	}
	if a.mem.OpenUploads() != 0 {
		t.Fatal("rejected requests must not open S3 uploads")
	}

	b := newAPI(t, 1<<20)
	token, _ = b.login("admin", testPassword)
	up := b.startUpload(token)
	base := "/v1/appointments/" + up.id
	if code, _ := b.jsonDo(http.MethodPost, base+"/upload/parts", token, map[string]any{"part_numbers": []int{4}}); code != http.StatusBadRequest {
		t.Fatalf("part out of range: %d", code)
	}
	if code, _ := b.jsonDo(http.MethodPost, base+"/upload/parts", token, map[string]any{"part_numbers": []int{}}); code != http.StatusBadRequest {
		t.Fatalf("no parts: %d", code)
	}
	if code, _ := b.jsonDo(http.MethodPost, base+"/upload/complete", token, completeBody(`"e1"`)); code != http.StatusBadRequest {
		t.Fatalf("missing parts: %d", code)
	}
}

func TestUploadBelongsToItsDoctor(t *testing.T) {
	a := newAPI(t, 1<<20)
	admin, _ := a.login("admin", testPassword)
	up := a.startUpload(admin)
	a.addDoctor("vet2", "pw")
	other, _ := a.login("vet2", "pw")
	base := "/v1/appointments/" + up.id
	for method, path := range map[string]string{http.MethodGet: "/upload", http.MethodDelete: "/upload", http.MethodPost: "/upload/parts"} {
		if code, _ := a.jsonDo(method, base+path, other, map[string]any{"part_numbers": []int{1}}); code != http.StatusNotFound {
			t.Errorf("%s %s by another doctor: %d", method, path, code)
		}
	}
	if code, _ := a.jsonDo(http.MethodPost, base+"/upload/complete", other, completeBody(`"e1"`, `"e2"`, `"e3"`)); code != http.StatusNotFound {
		t.Errorf("complete by another doctor: %d", code)
	}
}

func mustHash(t *testing.T, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(hash)
}

func TestLoginLocksAfterRepeatedFailures(t *testing.T) {
	a := newAPI(t, 1<<20)
	for i := 0; i < store.MaxFailedLogins; i++ {
		if _, code := a.login("admin", "wrong password"); code != http.StatusUnauthorized {
			t.Fatalf("failure #%d: %d", i+1, code)
		}
	}
	// Even the right password is refused, and the answer is the usual one.
	if _, code := a.login("admin", testPassword); code != http.StatusUnauthorized {
		t.Fatalf("a locked account must refuse the right password too: %d", code)
	}
	var failed int
	err := a.env.Admin(t).QueryRow(context.Background(), `SELECT count(*) FROM aura.audit_log WHERE action = 'login_failed'`).Scan(&failed)
	if err != nil || failed != store.MaxFailedLogins+1 {
		t.Fatalf("every refused login must be audited: %d %v", failed, err)
	}
}

func TestDisabledDoctorIsSignedOut(t *testing.T) {
	a := newAPI(t, 1<<20)
	u := a.addDoctor("vet2", "pw")
	token, code := a.login("vet2", "pw")
	if code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	if resp, _ := a.do(http.MethodGet, "/v1/appointments", token, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("before: %d", resp.StatusCode)
	}
	if err := a.db.SetActive(context.Background(), u.ID, false); err != nil {
		t.Fatal(err)
	}
	if resp, _ := a.do(http.MethodGet, "/v1/appointments", token, nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a disabled doctor's token must stop working: %d", resp.StatusCode)
	}
	if _, code := a.login("vet2", "pw"); code != http.StatusUnauthorized {
		t.Fatalf("a disabled doctor must not log in: %d", code)
	}
}

func TestAuditTrail(t *testing.T) {
	a := newAPI(t, 1<<20)
	token, _ := a.login("admin", testPassword)
	_, data := a.upload(token, "visit.m4a", "RIFF-audio-bytes")
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &created)
	a.waitDone(token, created.ID)

	base := "/v1/appointments/" + created.ID
	a.do(http.MethodGet, base+"/audio", token, nil, nil)
	a.do(http.MethodPut, base+"/card", token, strings.NewReader(`{"sections":[{"fields":[{"key":"pet_name","value":"Мурка"}]}]}`), nil)
	a.do(http.MethodPost, base+"/card/regenerate", token, nil, nil)
	a.waitDone(token, created.ID)
	a.do(http.MethodPost, "/v1/auth/logout", token, nil, nil)

	got := strings.Join(a.auditActions(), ",")
	if want := "login_ok,upload_create,audio_access,card_edit,card_regenerate,logout"; got != want {
		t.Fatalf("audit trail:\n got %s\nwant %s", got, want)
	}
	var revisions int
	if err := a.env.Admin(t).QueryRow(context.Background(), `SELECT count(*) FROM aura.card_revisions`).Scan(&revisions); err != nil || revisions != 1 {
		t.Fatalf("revisions: %d %v", revisions, err)
	}
}

func TestHealthIsUnavailableWithoutDatabase(t *testing.T) {
	down := httptest.NewServer(&health.Handler{DBOK: func(context.Context) bool { return false }})
	defer down.Close()
	resp, err := http.Get(down.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("health without a database: %d", resp.StatusCode)
	}
	up := httptest.NewServer(&health.Handler{DBOK: func(context.Context) bool { return true }})
	defer up.Close()
	resp, err = http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health with a database: %d", resp.StatusCode)
	}
}

func TestRealIPIsTrustedOnlyFromTheLocalProxy(t *testing.T) {
	var seen string
	h := realIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.RemoteAddr }))
	for _, c := range []struct{ remote, header, want string }{
		{"127.0.0.1:5555", "203.0.113.9", "203.0.113.9:0"},        // nginx on this machine
		{"[::1]:5555", "2001:db8::1", "[2001:db8::1]:0"},          // same, over IPv6
		{"198.51.100.4:5555", "203.0.113.9", "198.51.100.4:5555"}, // a direct caller cannot forge it
		{"127.0.0.1:5555", "not-an-ip", "127.0.0.1:5555"},
		{"127.0.0.1:5555", "", "127.0.0.1:5555"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.header != "" {
			r.Header.Set("X-Real-IP", c.header)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if seen != c.want {
			t.Errorf("remote %s, X-Real-IP %q: got %s, want %s", c.remote, c.header, seen, c.want)
		}
	}
}
