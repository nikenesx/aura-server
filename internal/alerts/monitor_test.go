package alerts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/store"
)

type fakeDB struct {
	failed []store.AlertAppointment
	stuck  []store.AlertAppointment
	day    store.DaySummary
}

func (f *fakeDB) FailedSince(context.Context, time.Time) ([]store.AlertAppointment, error) {
	out := f.failed
	f.failed = nil
	return out, nil
}

func (f *fakeDB) StuckSince(context.Context, time.Time) ([]store.AlertAppointment, error) {
	return f.stuck, nil
}

func (f *fakeDB) DaySummary(context.Context, time.Time) (store.DaySummary, error) { return f.day, nil }

// fakeTelegram is a bot API that keeps what it was sent.
func fakeTelegram(t *testing.T) (*Telegram, func() []string) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/botsecret/sendMessage") {
			t.Errorf("path %s", r.URL.Path)
		}
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, body.Text)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	tg := NewTelegram("secret", []string{"42"})
	tg.BaseURL = srv.URL
	return tg, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func TestServerDownIsReportedOnceThenRecovered(t *testing.T) {
	tg, sent := fakeTelegram(t)
	asr := "unavailable"
	check := func(context.Context) health.Status {
		return health.Status{Status: "ok", DB: "ok", ASR: asr, LLM: "ok", S3: "ok"}
	}
	clock := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	m := NewMonitor(&fakeDB{}, check, tg)
	m.now = func() time.Time { return clock }
	ctx := context.Background()

	m.Tick(ctx) // first seen
	clock = clock.Add(2 * time.Minute)
	m.Tick(ctx) // not long enough yet
	if len(sent()) != 0 {
		t.Fatalf("too early: %v", sent())
	}
	clock = clock.Add(4 * time.Minute)
	m.Tick(ctx)
	clock = clock.Add(time.Minute)
	m.Tick(ctx) // no repeat within 30 minutes
	if got := sent(); len(got) != 1 || !strings.Contains(got[0], "ASR") {
		t.Fatalf("down: %v", got)
	}
	clock = clock.Add(31 * time.Minute)
	m.Tick(ctx)
	if len(sent()) != 2 {
		t.Fatalf("repeat: %v", sent())
	}
	asr = "ok"
	m.Tick(ctx)
	if got := sent(); len(got) != 3 || !strings.Contains(got[2], "снова работает") {
		t.Fatalf("recovered: %v", got)
	}
	if ev := m.Events(); len(ev) != 3 || ev[0].Kind != "resolved" || !ev[0].Sent {
		t.Fatalf("events: %+v", ev)
	}
}

func TestShortOutageIsNotReported(t *testing.T) {
	tg, sent := fakeTelegram(t)
	asr := "unavailable"
	check := func(context.Context) health.Status { return health.Status{DB: "ok", ASR: asr, LLM: "ok", S3: "ok"} }
	clock := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	m := NewMonitor(&fakeDB{}, check, tg)
	m.now = func() time.Time { return clock }
	m.Tick(context.Background())
	clock = clock.Add(time.Minute)
	asr = "ok"
	m.Tick(context.Background())
	if len(sent()) != 0 {
		t.Fatalf("sent: %v", sent())
	}
}

func TestFailuresStuckAndSummary(t *testing.T) {
	tg, sent := fakeTelegram(t)
	db := &fakeDB{
		failed: []store.AlertAppointment{
			{ID: "a1", ClinicName: "Клиника", UserName: "Иванов", Status: store.StatusFailed, Error: "asr broke"},
			{ID: "a2", ClinicName: "Клиника", UserName: "Петров", Status: store.StatusDone, CardError: "llm broke"},
		},
		stuck: []store.AlertAppointment{{ID: "a3", ClinicName: "Клиника", UserName: "Иванов", Status: store.StatusQueued}},
		day:   store.DaySummary{Total: 7, Done: 6, CardFailed: 1, AvgProcessingSec: 95},
	}
	// 20:05 in Moscow.
	clock := time.Date(2026, 12, 10, 17, 5, 0, 0, time.UTC)
	m := NewMonitor(db, nil, tg)
	m.lastSummary = "" // pretend the process started in the morning
	m.now = func() time.Time { return clock }
	m.Tick(context.Background())
	got := sent()
	if len(got) != 3 {
		t.Fatalf("sent: %v", got)
	}
	if !strings.Contains(got[0], "asr broke") || !strings.Contains(got[0], "нет карточки") {
		t.Fatalf("failures: %s", got[0])
	}
	if !strings.Contains(got[1], "Обработка стоит") || !strings.Contains(got[2], "Приёмов: 7") {
		t.Fatalf("stuck/summary: %v", got[1:])
	}
	// Nothing new: nothing sent, and the summary goes once a day.
	clock = clock.Add(time.Minute)
	m.Tick(context.Background())
	if len(sent()) != 3 {
		t.Fatalf("repeated: %v", sent()[3:])
	}
}

func TestWithoutTelegramEventsStillShow(t *testing.T) {
	db := &fakeDB{failed: []store.AlertAppointment{{ID: "a1", Status: store.StatusFailed, Error: "x"}}}
	m := NewMonitor(db, nil, nil)
	m.Tick(context.Background())
	if ev := m.Events(); len(ev) != 1 || ev[0].Sent {
		t.Fatalf("events: %+v", ev)
	}
}
