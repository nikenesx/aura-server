package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nikenesx/aura-server/internal/store"
)

func TestNoTokenNoDashboard(t *testing.T) {
	h := NewHandler("", true, nil)
	if h != nil {
		t.Fatal("an empty token must give no handler")
	}
	r := chi.NewRouter()
	h.Routes(r)
	for _, path := range []string{"/admin/", "/admin/api/overview"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
}

func TestCookieExpiresAndDependsOnTheToken(t *testing.T) {
	now := time.Now()
	h := NewHandler("token-one-0123456789abcdef", true, nil)
	h.now = func() time.Time { return now }
	value := h.sign(now.Add(time.Hour))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: value})

	if !h.validCookie(req, now) {
		t.Fatal("fresh cookie refused")
	}
	if h.validCookie(req, now.Add(2*time.Hour)) {
		t.Fatal("expired cookie accepted")
	}
	other := NewHandler("token-two-0123456789abcdef", true, nil)
	if other.validCookie(req, now) {
		t.Fatal("a new token must sign everyone out")
	}
}

func TestCapacityComesFromTheCardStage(t *testing.T) {
	l := store.Load{
		Stages: []store.StageLoad{{Stage: store.StageTranscribe, Runs: 10, AvgSec: 20}, {Stage: store.StageCard, Runs: 10, AvgSec: 72, SecPerAudioMin: 2}},
		Hours:  []store.HourLoad{{Hour: time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC), CardS: 720}, {CardS: 360}},
	}
	c := capacity(l)
	// 72 s a card: 50 an hour flat out, 30 at 60% busy; 2 s a recorded minute: 1080 minutes.
	if !c.Known || c.MaxPerHour != 50 || c.PerHour != 30 || c.AudioMinPerHour != 1080 {
		t.Fatalf("capacity %+v", c)
	}
	if c.PeakBusy != 0.2 || c.PeakHour != "2026-12-22T11:00" || c.Headroom != 3 {
		t.Fatalf("peak %+v", c)
	}
	if capacity(store.Load{}).Known {
		t.Fatal("no cards, no capacity")
	}
}
