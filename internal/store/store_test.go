package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Run(m)) }

var ctx = context.Background()

// addAppointment creates a queued appointment of the user and returns its id.
func addAppointment(t *testing.T, e *storetest.Env, u store.User, name string, created time.Time) string {
	t.Helper()
	id := store.NewID()
	err := e.DB.CreateAppointment(ctx, store.Appointment{
		ID: id, ClinicID: u.ClinicID, UserID: u.ID, CreatedAt: created, Filename: name, AudioKey: id + ".m4a", AudioBytes: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// sameJSON compares JSON documents, ignoring the whitespace and key order jsonb normalizes.
func sameJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("got %q: %v", got, err)
	}
	_ = json.Unmarshal([]byte(want), &b)
	ga, _ := json.Marshal(a)
	gb, _ := json.Marshal(b)
	if string(ga) != string(gb) {
		t.Fatalf("got %s, want %s", ga, gb)
	}
}

func TestMigrations(t *testing.T) {
	e := storetest.New(t)
	if err := e.DB.CheckSchema(ctx); err != nil {
		t.Fatal(err)
	}
	// Running them again changes nothing.
	if err := store.Migrate(ctx, e.MigrateDSN); err != nil {
		t.Fatal(err)
	}
	list, err := store.MigrationStatuses(ctx, e.MigrateDSN)
	if err != nil || len(list) == 0 || !list[len(list)-1].Applied {
		t.Fatalf("status: %v %+v", err, list)
	}

	// One step down leaves the schema behind what the binary needs; up repairs it.
	if err := store.MigrateDownOne(ctx, e.MigrateDSN); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.CheckSchema(ctx); err == nil {
		t.Fatal("a rolled back schema must fail the check")
	}
	if err := store.Migrate(ctx, e.MigrateDSN); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.CheckSchema(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestParallelMigrationsDoNotCollide(t *testing.T) {
	e := storetest.New(t)
	if err := store.MigrateDownOne(ctx, e.MigrateDSN); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 3)
	for range 3 {
		go func() { errs <- store.Migrate(ctx, e.MigrateDSN) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatalf("parallel migrate: %v", err)
		}
	}
}

func TestSessionExpiryAndDisabledUsers(t *testing.T) {
	e := storetest.New(t)
	db := e.DB
	u := e.AddUser(t, "vet1")
	now := time.Now()
	live, old := []byte("0123456789abcdef0123456789abcdef"), []byte("fedcba9876543210fedcba9876543210")
	if err := db.CreateSession(ctx, store.Session{TokenHash: live, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), IP: "203.0.113.7", UserAgent: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, store.Session{TokenHash: old, UserID: u.ID, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.SessionUser(ctx, live, now); err != nil || got.ID != u.ID || got.ClinicName != "Test clinic" || got.Role != store.RoleDoctor {
		t.Fatalf("live session: %v %+v", err, got)
	}
	if _, err := db.SessionUser(ctx, old, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired session: %v", err)
	}

	// Switching an account off ends its sessions and keeps new ones out.
	if err := db.SetActive(ctx, u.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SessionUser(ctx, live, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a disabled user must lose the session: %v", err)
	}
	var n int
	if err := e.Admin(t).QueryRow(ctx, `SELECT count(*) FROM aura.sessions WHERE user_id = $1`, u.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("switching off must delete every session: %d %v", n, err)
	}
	if err := db.SetActive(ctx, u.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, store.Session{TokenHash: live, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteSession(ctx, live); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SessionUser(ctx, live, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted session: %v", err)
	}
}

func TestArchivedClinicLosesSessions(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	tok := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	_ = e.DB.CreateSession(ctx, store.Session{TokenHash: tok, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	if _, err := e.Admin(t).Exec(ctx, `UPDATE aura.clinics SET archived_at = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.SessionUser(ctx, tok, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("archived clinic: %v", err)
	}
}

func TestTouchSessionIsRateLimited(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	tok := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	_ = e.DB.CreateSession(ctx, store.Session{TokenHash: tok, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	admin := e.Admin(t)
	lastSeen := func() time.Time {
		var at time.Time
		if err := admin.QueryRow(ctx, `SELECT last_seen_at FROM aura.sessions`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}

	before := lastSeen()
	if err := e.DB.TouchSession(ctx, tok, 30*24*time.Hour, store.Client{}); err != nil {
		t.Fatal(err)
	}
	if !lastSeen().Equal(before) {
		t.Fatal("a fresh session must not be written again")
	}
	if _, err := admin.Exec(ctx, `UPDATE aura.sessions SET last_seen_at = now() - interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	stale := lastSeen()
	if err := e.DB.TouchSession(ctx, tok, 30*24*time.Hour, store.Client{}); err != nil {
		t.Fatal(err)
	}
	if !lastSeen().After(stale) {
		t.Fatal("a stale session must be refreshed")
	}
	// In use: it now ends 30 days from now, not an hour after the login.
	var expires time.Time
	if err := admin.QueryRow(ctx, `SELECT expires_at FROM aura.sessions`).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(expires); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("expires in %v", d)
	}
	// Never shortened.
	if _, err := admin.Exec(ctx, `UPDATE aura.sessions SET last_seen_at = now() - interval '10 minutes', expires_at = now() + interval '90 days'`); err != nil {
		t.Fatal(err)
	}
	_ = e.DB.TouchSession(ctx, tok, time.Hour, store.Client{})
	if err := admin.QueryRow(ctx, `SELECT expires_at FROM aura.sessions`).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if time.Until(expires) < 80*24*time.Hour {
		t.Fatalf("shortened: %v", time.Until(expires))
	}
}

func TestLoginLockout(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	for i := 1; i < store.MaxFailedLogins; i++ {
		if err := e.DB.RecordLoginFailure(ctx, u.ID); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := e.DB.UserByUsername(ctx, "vet1")
	if got.FailedLogins != store.MaxFailedLogins-1 || got.Locked(time.Now()) {
		t.Fatalf("not locked yet: %+v", got)
	}
	if err := e.DB.RecordLoginFailure(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.UserByUsername(ctx, "vet1")
	if !got.Locked(time.Now()) || got.LockedUntil.Before(time.Now().Add(store.LockDuration-time.Minute)) {
		t.Fatalf("the 10th failure must lock for %v: %+v", store.LockDuration, got)
	}
	if err := e.DB.RecordLoginSuccess(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = e.DB.UserByUsername(ctx, "vet1")
	if got.Locked(time.Now()) || got.FailedLogins != 0 || got.LastLoginAt == nil {
		t.Fatalf("success must reset: %+v", got)
	}
}

func TestUsernamesAreUniqueAndCaseInsensitive(t *testing.T) {
	e := storetest.New(t)
	e.AddUser(t, "ivanova")
	_, err := e.DB.CreateUser(ctx, store.User{ClinicID: e.Clinic.ID, Username: "ivanova", PasswordHash: "x", DisplayName: "x", Role: store.RoleDoctor})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate username: %v", err)
	}
	if u, err := e.DB.UserByUsername(ctx, "IVANOVA"); err != nil || u.Username != "ivanova" {
		t.Fatalf("lookup must ignore case: %v %+v", err, u)
	}
	if _, err := e.DB.CreateUser(ctx, store.User{ClinicID: e.Clinic.ID, Username: "x y", PasswordHash: "x", DisplayName: "x", Role: store.RoleDoctor}); err == nil {
		t.Fatal("the username pattern must be enforced by the database")
	}
	if _, err := e.DB.CreateUser(ctx, store.User{ClinicID: store.NewID(), Username: "other", PasswordHash: "x", DisplayName: "x", Role: store.RoleDoctor}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown clinic: %v", err)
	}
}

func TestSetPasswordEndsSessions(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	tok := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	_ = e.DB.CreateSession(ctx, store.Session{TokenHash: tok, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	if err := e.DB.SetPassword(ctx, u.ID, "new-hash"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.SessionUser(ctx, tok, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a password change must end sessions: %v", err)
	}
	if got, _ := e.DB.UserByUsername(ctx, "vet1"); got.PasswordHash != "new-hash" {
		t.Fatalf("hash: %+v", got)
	}
}

func TestAppointmentLifecycle(t *testing.T) {
	e := storetest.New(t)
	db := e.DB
	u1, u2 := e.AddUser(t, "vet1"), e.AddUser(t, "vet2")
	id := addAppointment(t, e, u1, "rec.m4a", time.Now())

	if _, err := db.Appointment(ctx, id, u2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("other user's appointment: %v", err)
	}
	if _, err := db.Appointment(ctx, "not-a-uuid", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
	a, err := db.Appointment(ctx, id, u1.ID)
	if err != nil || a.Status != store.StatusQueued || a.Card != nil || a.ClinicID != e.Clinic.ID {
		t.Fatalf("new appointment: %v %+v", err, a)
	}
	if next, err := db.NextInTurn(ctx, nil, nil, store.StatusQueued); err != nil || next.ID != id {
		t.Fatalf("next queued: %v %+v", err, next)
	}

	if err := db.SetStatus(ctx, id, store.StatusTranscribing, 2); err != nil {
		t.Fatal(err)
	}
	_ = db.SetProgress(ctx, id, 30)
	_ = db.SetProgress(ctx, id, 10)
	if a, _ := db.Appointment(ctx, id, ""); a.Progress != 30 {
		t.Fatalf("progress must not go back: %d", a.Progress)
	}

	if err := db.SaveTranscript(ctx, id, json.RawMessage(`{"text":"hi","phrases":[]}`), json.RawMessage(`[0.5]`), 12.5); err != nil {
		t.Fatal(err)
	}
	card := json.RawMessage(`{"template":"t","sections":[{"fields":[{"key":"pet_name","value":"Муся"},{"key":"diagnosis","value":"Отит"}]}]}`)
	if err := db.FinishCard(ctx, id, card); err != nil {
		t.Fatal(err)
	}
	a, _ = db.Appointment(ctx, id, u1.ID)
	if a.Status != store.StatusDone || a.Progress != 100 || a.DurationSec != 12.5 || a.CardEditedAt != nil {
		t.Fatalf("finished: %+v", a)
	}
	sameJSON(t, a.Card, string(card))
	sameJSON(t, a.Transcript, `{"text":"hi","phrases":[]}`)
	sameJSON(t, a.Waveform, `[0.5]`)
	if a.PetName != "Муся" || a.Diagnosis != "Отит" || a.Species != "" {
		t.Fatalf("summary columns: %+v", a)
	}

	edited := json.RawMessage(`{"template":"t","sections":[{"fields":[{"key":"pet_name","value":"Мурка"}]}],"text":"edited"}`)
	if err := db.SaveCardEdit(ctx, id, u2.ID, edited, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("other user's edit: %v", err)
	}
	if err := db.SaveCardEdit(ctx, id, u1.ID, edited, "203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	a, _ = db.Appointment(ctx, id, u1.ID)
	sameJSON(t, a.Card, string(edited))
	sameJSON(t, a.CardGenerated, string(card))
	if a.CardEditedAt == nil || a.PetName != "Мурка" || a.Diagnosis != "" {
		t.Fatalf("edit should keep the model's version apart and refresh the summary: %+v", a)
	}

	if err := db.RestartCard(ctx, id, u1.ID, 50); err != nil {
		t.Fatal(err)
	}
	if a, _ := db.Appointment(ctx, id, ""); a.Status != store.StatusWritingCard {
		t.Fatalf("restarted: %s", a.Status)
	}
	if err := db.RestartCard(ctx, id, u1.ID, 50); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("restart while writing should be refused: %v", err)
	}
}

func TestCardEditLeavesRevisionAndAuditTrail(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	id := addAppointment(t, e, u, "rec.m4a", time.Now())
	if err := e.DB.SaveCardEdit(ctx, id, u.ID, json.RawMessage(`{"a":1}`), ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("no card yet: %v", err)
	}
	_ = e.DB.SaveTranscript(ctx, id, json.RawMessage(`{"phrases":[]}`), nil, 1)
	_ = e.DB.FinishCard(ctx, id, json.RawMessage(`{"sections":[]}`))

	admin := e.Admin(t)
	count := func(query string) int {
		var n int
		if err := admin.QueryRow(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := 1; i <= 3; i++ {
		if err := e.DB.SaveCardEdit(ctx, id, u.ID, json.RawMessage(`{"sections":[],"n":`+string(rune('0'+i))+`}`), "203.0.113.7"); err != nil {
			t.Fatal(err)
		}
		if got := count(`SELECT count(*) FROM aura.card_revisions`); got != i {
			t.Fatalf("after %d edits: %d revisions", i, got)
		}
	}
	if got := count(`SELECT count(*) FROM aura.audit_log WHERE action = 'card_edit' AND host(ip) = '203.0.113.7' AND user_id IS NOT NULL`); got != 3 {
		t.Fatalf("card_edit audit rows: %d", got)
	}
}

func TestListShowsOnlyOwnFinishedAppointments(t *testing.T) {
	e := storetest.New(t)
	db := e.DB
	u1, u2 := e.AddUser(t, "vet1"), e.AddUser(t, "vet2")
	base := time.Now().Add(-time.Hour)
	var ids []string
	for i, name := range []string{"a1", "a2", "a3"} {
		ids = append(ids, addAppointment(t, e, u1, name, base.Add(time.Duration(i)*time.Minute)))
	}
	addAppointment(t, e, u2, "other", base)
	upload := store.NewID()
	err := db.CreateAppointment(ctx, store.Appointment{ID: upload, ClinicID: e.Clinic.ID, UserID: u1.ID, Filename: "u.m4a", AudioKey: "u.m4a",
		AudioBytes: 10, Status: store.StatusUploading, UploadID: "s3-upload"})
	if err != nil {
		t.Fatal(err)
	}

	page, err := db.ListAppointments(ctx, u1.ID, time.Time{}, 2)
	if err != nil || len(page) != 2 || page[0].ID != ids[2] || page[1].ID != ids[1] {
		t.Fatalf("first page: %v %+v", err, page)
	}
	if page[0].Transcript != nil || page[0].Card != nil {
		t.Fatal("the list must not carry documents")
	}
	page, err = db.ListAppointments(ctx, u1.ID, page[1].CreatedAt, 2)
	if err != nil || len(page) != 1 || page[0].ID != ids[0] {
		t.Fatalf("second page: %v %+v", err, page)
	}
	all, _ := db.ListAppointments(ctx, u1.ID, time.Time{}, 50)
	for _, a := range all {
		if a.UserID != u1.ID || a.Status == store.StatusUploading {
			t.Fatalf("foreign or unfinished row in the list: %+v", a)
		}
	}
}

func TestResetInterrupted(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	id := addAppointment(t, e, u, "x", time.Now())
	_ = e.DB.SetStatus(ctx, id, store.StatusTranscribing, 20)

	n, err := e.DB.ResetInterrupted(ctx)
	if err != nil || n != 1 {
		t.Fatalf("reset: %v %d", err, n)
	}
	if a, _ := e.DB.Appointment(ctx, id, ""); a.Status != store.StatusQueued || a.Progress != 0 {
		t.Fatalf("after reset: %+v", a)
	}
}

func TestUploadLifecycle(t *testing.T) {
	e := storetest.New(t)
	db := e.DB
	u1, u2 := e.AddUser(t, "vet1"), e.AddUser(t, "vet2")
	id := store.NewID()
	old := time.Now().Add(-48 * time.Hour)
	up := store.Appointment{ID: id, ClinicID: e.Clinic.ID, UserID: u1.ID, CreatedAt: old, Filename: "x.m4a", AudioKey: "k", AudioBytes: 10,
		Status: store.StatusUploading, UploadID: "s3-upload", ContentType: "audio/mp4"}
	if err := db.CreateAppointment(ctx, up); err != nil {
		t.Fatal(err)
	}
	queued := addAppointment(t, e, u1, "y", time.Now())

	got, err := db.Appointment(ctx, id, u1.ID)
	if err != nil || got.Status != store.StatusUploading || got.UploadID != "s3-upload" || got.ContentType != "audio/mp4" {
		t.Fatalf("uploading row: %v %+v", err, got)
	}
	if page, _ := db.ListAppointments(ctx, u1.ID, time.Time{}, 10); len(page) != 1 || page[0].ID != queued {
		t.Fatalf("history: %+v", page)
	}
	if next, err := db.NextInTurn(ctx, nil, nil, store.StatusQueued); err != nil || next.ID != queued {
		t.Fatalf("worker queue: %v %+v", err, next)
	}

	// UpdatedAt starts at the creation time, so the upload is stale until touched.
	if stale, _ := db.StaleUploads(ctx, time.Now().Add(-time.Hour)); len(stale) != 1 || stale[0].UploadID != "s3-upload" {
		t.Fatalf("stale: %+v", stale)
	}
	if err := db.TouchUpload(ctx, id, u1.ID); err != nil {
		t.Fatal(err)
	}
	if stale, _ := db.StaleUploads(ctx, time.Now().Add(-time.Hour)); len(stale) != 0 {
		t.Fatalf("touched upload is not stale: %+v", stale)
	}

	if err := db.FinishUpload(ctx, id, u2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("finish by another doctor: %v", err)
	}
	if err := db.DeleteUploading(ctx, id, u2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("delete by another doctor: %v", err)
	}
	if err := db.FinishUpload(ctx, id, u1.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = db.Appointment(ctx, id, u1.ID)
	if got.Status != store.StatusQueued || got.UploadID != "" {
		t.Fatalf("after finish: %+v", got)
	}
	if err := db.DeleteUploading(ctx, id, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("delete after finish: %v", err)
	}
}

func TestUploadIDOnlyWhileUploading(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	id := addAppointment(t, e, u, "x", time.Now())
	admin := e.Admin(t)

	_, err := admin.Exec(ctx, `UPDATE aura.appointments SET upload_id = 'leftover' WHERE id = $1`, id)
	assertPgCode(t, err, "23514") // check_violation
	_, err = admin.Exec(ctx, `UPDATE aura.appointments SET status = 'uploading' WHERE id = $1`, id)
	assertPgCode(t, err, "23514")
	_, err = admin.Exec(ctx, `UPDATE aura.appointments SET status = 'bogus' WHERE id = $1`, id)
	assertPgCode(t, err, "23514")
}

func assertPgCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("want SQLSTATE %s, got %v", code, err)
	}
}

func TestWorkerLockIsExclusive(t *testing.T) {
	e := storetest.New(t)
	first, ok, err := e.DB.AcquireWorkerLock(ctx)
	if err != nil || !ok {
		t.Fatalf("first lock: %v %v", ok, err)
	}
	if !first.Alive(ctx) {
		t.Fatal("the holder must see its lock")
	}
	if _, ok, err := e.DB.AcquireWorkerLock(ctx); err != nil || ok {
		t.Fatalf("a second worker must not get the lock: %v %v", ok, err)
	}
	first.Release()
	again, ok, err := e.DB.AcquireWorkerLock(ctx)
	if err != nil || !ok {
		t.Fatalf("lock after release: %v %v", ok, err)
	}
	again.Release()
}

// What the application role may and may not do: the point of roles.sql.
func TestRolePrivileges(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	if err := e.DB.Audit(ctx, store.Event{ClinicID: e.Clinic.ID, UserID: u.ID, Action: "login_ok", IP: "198.51.100.1", Details: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}

	app, err := pgx.Connect(ctx, e.AppDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close(ctx)

	var n int
	if err := app.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("aura_app must read the audit log through its search_path: %d %v", n, err)
	}
	for _, q := range []string{
		`UPDATE audit_log SET action = 'x'`,
		`DELETE FROM audit_log`,
		`TRUNCATE audit_log`,
		`DROP TABLE audit_log`,
		`CREATE TABLE aura.sneaky (id int)`,
		`ALTER TABLE users ADD COLUMN x int`,
		`UPDATE goose_db_version SET is_applied = false`,
	} {
		if _, err := app.Exec(ctx, q); err == nil {
			t.Errorf("aura_app must not be able to: %s", q)
		} else {
			assertPgCode(t, err, "42501") // insufficient_privilege (DROP/ALTER give 42501 for non-owners)
		}
	}
	// Ordinary work stays possible.
	if _, err := app.Exec(ctx, `UPDATE users SET updated_at = now()`); err != nil {
		t.Fatal(err)
	}
	var tc string
	if err := app.QueryRow(ctx, `SELECT current_setting('statement_timeout')`).Scan(&tc); err != nil || tc != "15s" {
		t.Fatalf("statement_timeout: %q %v", tc, err)
	}

	ro, err := pgx.Connect(ctx, e.ReadonlyDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close(ctx)
	if err := ro.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&n); err != nil {
		t.Fatalf("readonly must read: %v", err)
	}
	if _, err := ro.Exec(ctx, `DELETE FROM users`); err == nil {
		t.Error("aura_readonly must not write")
	}
	if _, err := ro.Exec(ctx, `SELECT password_hash FROM users`); err == nil {
		t.Error("aura_readonly must not read password hashes")
	}
	if _, err := ro.Exec(ctx, `SELECT token_hash FROM sessions`); err == nil {
		t.Error("aura_readonly must not read session tokens")
	}
	if _, err := ro.Exec(ctx, `SELECT username, role FROM users`); err != nil {
		t.Errorf("aura_readonly may read the other user columns: %v", err)
	}
}
