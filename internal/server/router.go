package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/nikenesx/aura-server/internal/admin"
	"github.com/nikenesx/aura-server/internal/appointments"
	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/health"
	"github.com/nikenesx/aura-server/internal/patients"
	"github.com/nikenesx/aura-server/internal/settings"
)

// NewRouter wires every route. adminHandler may be nil: then there is no /admin.
func NewRouter(healthHandler *health.Handler, authService *auth.Service, appointmentsHandler *appointments.Handler, patientsHandler *patients.Handler, settingsHandler *settings.Handler, adminHandler *admin.Handler) http.Handler {
	r := chi.NewRouter()

	for _, mw := range middlewareStack() {
		r.Use(mw)
	}

	r.Get("/health", healthHandler.ServeHTTP)
	r.Post("/v1/auth/login", authService.HandleLogin)
	adminHandler.Routes(r)

	r.Group(func(r chi.Router) {
		r.Use(authService.Require)
		r.Post("/v1/auth/logout", authService.HandleLogout)
		r.Get("/v1/auth/me", authService.HandleMe)
		r.Post("/v1/ping", authService.HandlePing)
		appointmentsHandler.Routes(r)
		patientsHandler.Routes(r)
		settingsHandler.Routes(r)
	})

	return r
}
