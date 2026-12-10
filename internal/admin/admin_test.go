package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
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
