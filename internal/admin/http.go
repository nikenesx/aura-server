// Package admin is the operator's dashboard at /admin: are appointments
// coming in, how processing goes, which clinics and doctors use the app and
// whether the servers are up. It is guarded by ADMIN_TOKEN, apart from the
// clinics' own accounts, and shows metadata only: never a transcript or a card.
package admin

import (
	"context"
	"embed"
	"io/fs"
	"log/slog"
	"net/http"
	"runtime"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nikenesx/aura-server/internal/alerts"
	"github.com/nikenesx/aura-server/internal/gpustats"
	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/version"
)

//go:embed static
var staticFiles embed.FS

// Chart and feed sizes.
const (
	chartDays = 30
	feedSize  = 50
)

type Metrics interface {
	Metrics(ctx context.Context, days, feed int) (store.Metrics, error)
}

type Handler struct {
	token   string
	secure  bool
	metrics Metrics
	// Health probes the servers; nil leaves them out.
	Health func(context.Context) health.Status
	// GPUProgress says whether ASR is transcribing now, and how far; nil leaves it out.
	GPUProgress func(context.Context) (fraction float64, active bool, err error)
	// Alerts lists the latest alerts; nil leaves them out.
	Alerts func() []alerts.Event
	// Loads reads the work the GPU server did; nil leaves the load page empty.
	Loads LoadSource
	// GPU lists the latest readings of the GPU server; nil leaves them out.
	GPU func() []gpustats.Sample

	now   func() time.Time
	fails failures
}

// NewHandler returns nil when token is empty: then there is no dashboard at all.
// secure marks the cookie Secure; only a local run over plain HTTP turns it off.
func NewHandler(token string, secure bool, m Metrics) *Handler {
	if token == "" {
		return nil
	}
	return &Handler{token: token, secure: secure, metrics: m, now: time.Now}
}

// Routes mounts the dashboard. A nil handler mounts nothing, so /admin is a 404.
func (h *Handler) Routes(r chi.Router) {
	if h == nil {
		return
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/admin/", http.FileServer(http.FS(static)))
	r.Route("/admin", func(r chi.Router) {
		r.Use(pageHeaders)
		r.Get("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/admin" {
				http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
				return
			}
			files.ServeHTTP(w, r)
		})
		r.Get("/app.js", files.ServeHTTP)
		r.Get("/app.css", files.ServeHTTP)
		r.Post("/login", h.login)
		r.Post("/logout", h.logout)
		r.With(h.require).Get("/api/overview", h.overview)
		r.With(h.require).Get("/api/load", h.load)
	})
}

// pageHeaders keep the dashboard out of frames, caches and search engines,
// and let it load nothing but its own files.
func pageHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "+
			"img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type serverView struct {
	Revision  string    `json:"revision"`
	StartedAt time.Time `json:"started_at"`
	UptimeSec int64     `json:"uptime_sec"`
	Go        string    `json:"go"`
}

type gpuView struct {
	Busy     bool    `json:"busy"`
	Progress float64 `json:"progress"`
	Known    bool    `json:"known"`
}

type summaryView struct {
	Today             int        `json:"today"`
	Week              int        `json:"week"`
	Total             int        `json:"total"`
	DoneToday         int        `json:"done_today"`
	FailedToday       int        `json:"failed_today"`
	CardFailedToday   int        `json:"card_failed_today"`
	Queued            int        `json:"queued"`
	Processing        int        `json:"processing"`
	Uploading         int        `json:"uploading"`
	OldestQueuedAt    *time.Time `json:"oldest_queued_at"`
	AvgRecordingSec   float64    `json:"avg_recording_sec"`
	AvgProcessingSec  float64    `json:"avg_processing_sec"`
	AvgUploadDelaySec float64    `json:"avg_upload_delay_sec"`
	LastAppointmentAt *time.Time `json:"last_appointment_at"`
	OnlineUsers       int        `json:"online_users"`
}

type dayView struct {
	Day    string `json:"day"`
	Done   int    `json:"done"`
	Failed int    `json:"failed"`
	Total  int    `json:"total"`
}

type clinicView struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Archived          bool       `json:"archived"`
	Users             int        `json:"users"`
	Week              int        `json:"week"`
	Total             int        `json:"total"`
	LastAppointmentAt *time.Time `json:"last_appointment_at"`
	VetManager        bool       `json:"vetmanager"`
}

type userView struct {
	ClinicName        string     `json:"clinic"`
	Name              string     `json:"name"`
	Username          string     `json:"username"`
	Role              string     `json:"role"`
	Active            bool       `json:"active"`
	LastLoginAt       *time.Time `json:"last_login_at"`
	LastSeenAt        *time.Time `json:"last_seen_at"`
	AppVersion        string     `json:"app_version"`
	Platform          string     `json:"platform"`
	Online            bool       `json:"online"`
	Week              int        `json:"week"`
	LastAppointmentAt *time.Time `json:"last_appointment_at"`
}

type appointmentView struct {
	ID            string     `json:"id"`
	CreatedAt     time.Time  `json:"created_at"`
	RecordedAt    *time.Time `json:"recorded_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	ProcessingSec *float64   `json:"processing_sec"`
	Clinic        string     `json:"clinic"`
	User          string     `json:"user"`
	Status        string     `json:"status"`
	Progress      int        `json:"progress"`
	DurationSec   float64    `json:"duration_sec"`
	AudioBytes    int64      `json:"audio_bytes"`
	Error         string     `json:"error"`
	CardError     string     `json:"card_error"`
}

type overviewView struct {
	GeneratedAt  time.Time         `json:"generated_at"`
	Server       serverView        `json:"server"`
	Health       *health.Status    `json:"health"`
	GPU          gpuView           `json:"gpu"`
	Summary      summaryView       `json:"summary"`
	Days         []dayView         `json:"days"`
	Clinics      []clinicView      `json:"clinics"`
	Users        []userView        `json:"users"`
	Appointments []appointmentView `json:"appointments"`
	Alerts       []alerts.Event    `json:"alerts"`
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	m, err := h.metrics.Metrics(r.Context(), chartDays, feedSize)
	if err != nil {
		slog.Error("admin metrics", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	now := h.now()
	out := overviewView{
		GeneratedAt: now.UTC(),
		Server: serverView{
			Revision: version.Revision, StartedAt: version.Started.UTC(),
			UptimeSec: int64(now.Sub(version.Started).Seconds()), Go: runtime.Version(),
		},
		Days:         []dayView{},
		Clinics:      []clinicView{},
		Users:        []userView{},
		Appointments: []appointmentView{},
		Alerts:       []alerts.Event{},
	}
	if h.Health != nil {
		st := h.Health(r.Context())
		out.Health = &st
	}
	if h.GPUProgress != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		fraction, active, err := h.GPUProgress(ctx)
		cancel()
		out.GPU = gpuView{Busy: active, Progress: fraction, Known: err == nil}
	}
	if h.Alerts != nil {
		out.Alerts = append(out.Alerts, h.Alerts()...)
	}

	s := m.Summary
	out.Summary = summaryView{
		Today: s.Today, Week: s.Week, Total: s.Total, DoneToday: s.DoneToday, FailedToday: s.FailedToday,
		CardFailedToday: s.CardFailedToday, Queued: s.Queued, Processing: s.Processing, Uploading: s.Uploading,
		OldestQueuedAt: s.OldestQueuedAt, AvgRecordingSec: s.AvgRecordingSec, AvgProcessingSec: s.AvgProcessingSec,
		AvgUploadDelaySec: s.AvgUploadDelaySec, LastAppointmentAt: s.LastAppointmentAt, OnlineUsers: s.OnlineUsers,
	}
	for _, d := range m.Days {
		out.Days = append(out.Days, dayView(d))
	}
	for _, c := range m.Clinics {
		out.Clinics = append(out.Clinics, clinicView(c))
	}
	for _, u := range m.Users {
		out.Users = append(out.Users, userView{
			ClinicName: u.ClinicName, Name: u.Name, Username: u.Username, Role: u.Role, Active: u.Active,
			LastLoginAt: u.LastLoginAt, LastSeenAt: u.LastSeenAt, AppVersion: u.AppVersion, Platform: u.Platform,
			Online: u.Online, Week: u.Week, LastAppointmentAt: u.LastAppointmentAt,
		})
	}
	for _, a := range m.Appointments {
		out.Appointments = append(out.Appointments, appointmentView{
			ID: a.ID, CreatedAt: a.CreatedAt, RecordedAt: a.RecordedAt, FinishedAt: a.FinishedAt,
			ProcessingSec: a.ProcessingSec, Clinic: a.ClinicName, User: a.UserName, Status: string(a.Status),
			Progress: a.Progress, DurationSec: a.DurationSec, AudioBytes: a.AudioBytes, Error: a.Error, CardError: a.CardError,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
