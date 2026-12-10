package admin

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nikenesx/aura-server/internal/httpx"
)

const (
	cookieName = "aura_admin"
	cookieTTL  = 7 * 24 * time.Hour
	// Wrong tokens one address may try in failWindow before it is refused.
	maxFails   = 10
	failWindow = 15 * time.Minute
)

// sign makes the cookie: its expiry and an HMAC of it keyed by the admin
// token. Changing ADMIN_TOKEN signs everyone out.
func (h *Handler) sign(expires time.Time) string {
	exp := strconv.FormatInt(expires.Unix(), 10)
	return exp + "." + h.mac(exp)
}

func (h *Handler) mac(exp string) string {
	m := hmac.New(sha256.New, []byte(h.token))
	m.Write([]byte("aura-admin:" + exp))
	return hex.EncodeToString(m.Sum(nil))
}

func (h *Handler) validCookie(r *http.Request, now time.Time) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	exp, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || now.Unix() >= unix {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(h.mac(exp)))
}

// require answers 401 to a request without a valid admin cookie.
func (h *Handler) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.validCookie(r, h.now()) {
			httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r)
	if h.fails.blocked(ip, h.now()) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too many attempts")
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {\"token\"}")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Token)), []byte(h.token)) != 1 {
		h.fails.add(ip, h.now())
		slog.Warn("admin login failed", "ip", ip)
		httpx.WriteError(w, http.StatusUnauthorized, "wrong token")
		return
	}
	h.fails.clear(ip)
	expires := h.now().Add(cookieTTL)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: h.sign(expires), Path: "/admin", Expires: expires,
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteStrictMode,
	})
	slog.Info("admin login", "ip", ip)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/admin", MaxAge: -1,
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// failures counts wrong tokens per address. nginx limits the rate too; this
// holds when the API is reached some other way.
type failures struct {
	mu sync.Mutex
	at map[string][]time.Time
}

func (f *failures) recent(ip string, now time.Time) []time.Time {
	kept := f.at[ip][:0]
	for _, t := range f.at[ip] {
		if now.Sub(t) < failWindow {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(f.at, ip)
		return nil
	}
	f.at[ip] = kept
	return kept
}

func (f *failures) blocked(ip string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.recent(ip, now)) >= maxFails
}

func (f *failures) add(ip string, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.at == nil {
		f.at = map[string][]time.Time{}
	}
	f.at[ip] = append(f.recent(ip, now), now)
}

func (f *failures) clear(ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.at, ip)
}
