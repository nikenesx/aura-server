package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestMetricsCountsAndTimes(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	admin := e.Admin(t)
	recorded := time.Now().Add(-2 * time.Hour)

	add := func(status store.Status) string {
		t.Helper()
		id := store.NewID()
		a := store.Appointment{ID: id, ClinicID: e.Clinic.ID, UserID: u.ID, Filename: "a.wav", AudioKey: id, AudioBytes: 1000, Status: status}
		if status == store.StatusUploading {
			a.UploadID = "up-" + id
		}
		if status == store.StatusQueued {
			a.RecordedAt = &recorded
		}
		if err := e.DB.CreateAppointment(ctx, a); err != nil {
			t.Fatal(err)
		}
		return id
	}

	done := add(store.StatusQueued)
	if err := e.DB.SetStatus(ctx, done, store.StatusTranscribing, 5); err != nil {
		t.Fatal(err)
	}
	// Processing took 40 seconds.
	if _, err := admin.Exec(ctx, `UPDATE aura.appointments SET processing_started_at = now() - interval '40 seconds' WHERE id = $1`, done); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.SetStatus(ctx, done, store.StatusWritingCard, 60); err != nil {
		t.Fatal(err)
	}
	if err := e.DB.FinishCard(ctx, done, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	failed := add(store.StatusQueued)
	if err := e.DB.Fail(ctx, failed, "asr broke"); err != nil {
		t.Fatal(err)
	}
	noCard := add(store.StatusQueued)
	if err := e.DB.FailCard(ctx, noCard, "llm broke"); err != nil {
		t.Fatal(err)
	}
	add(store.StatusQueued)
	add(store.StatusUploading)

	m, err := e.DB.Metrics(ctx, 30, 50)
	if err != nil {
		t.Fatal(err)
	}
	s := m.Summary
	if s.Today != 4 || s.Total != 4 || s.DoneToday != 1 || s.FailedToday != 1 || s.CardFailedToday != 1 {
		t.Fatalf("counts: %+v", s)
	}
	if s.Queued != 1 || s.Uploading != 1 || s.Processing != 0 || s.OldestQueuedAt == nil {
		t.Fatalf("pipeline: %+v", s)
	}
	if s.AvgProcessingSec < 39 || s.AvgProcessingSec > 45 {
		t.Fatalf("processing %v", s.AvgProcessingSec)
	}
	if s.AvgUploadDelaySec < 7100 || s.AvgUploadDelaySec > 7300 {
		t.Fatalf("upload delay %v", s.AvgUploadDelaySec)
	}
	if len(m.Days) != 30 || m.Days[29].Total != 4 || m.Days[29].Done != 1 || m.Days[29].Failed != 2 {
		t.Fatalf("days: %+v", m.Days[len(m.Days)-1])
	}
	if len(m.Clinics) != 1 || m.Clinics[0].Total != 4 || m.Clinics[0].Users != 1 {
		t.Fatalf("clinics: %+v", m.Clinics)
	}
	if len(m.Appointments) != 5 {
		t.Fatalf("feed: %d", len(m.Appointments))
	}
	for _, a := range m.Appointments {
		if a.ID == done && (a.FinishedAt == nil || a.ProcessingSec == nil) {
			t.Fatalf("done appointment without times: %+v", a)
		}
	}

	failures, err := e.DB.FailedSince(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 2 {
		t.Fatalf("failures: %+v", failures)
	}
	day, err := e.DB.DaySummary(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if day.Total != 4 || day.Done != 1 || day.Failed != 1 || day.CardFailed != 1 {
		t.Fatalf("day: %+v", day)
	}
}

func TestTouchSessionRecordsTheApp(t *testing.T) {
	e := storetest.New(t)
	u := e.AddUser(t, "vet1")
	tok := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	_ = e.DB.CreateSession(ctx, store.Session{TokenHash: tok, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})

	// A fresh session is still written when the app's version is new to it.
	if err := e.DB.TouchSession(ctx, tok, time.Hour, store.Client{Version: "1.4.0", Platform: "windows"}); err != nil {
		t.Fatal(err)
	}
	// An older app says nothing and leaves the version alone.
	if err := e.DB.TouchSession(ctx, tok, time.Hour, store.Client{}); err != nil {
		t.Fatal(err)
	}
	m, err := e.DB.Metrics(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Users) != 1 || m.Users[0].AppVersion != "1.4.0" || m.Users[0].Platform != "windows" || !m.Users[0].Online {
		t.Fatalf("users: %+v", m.Users)
	}
	if m.Summary.OnlineUsers != 1 {
		t.Fatalf("online: %d", m.Summary.OnlineUsers)
	}
}
