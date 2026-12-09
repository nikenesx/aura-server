// Package settings serves what a doctor can change about themselves and what a
// clinic sets for all its doctors.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/store"
)

const maxName = 60

type Store interface {
	ClinicSettings(ctx context.Context, clinicID string) (store.ClinicSettings, error)
	SetCardTemplate(ctx context.Context, clinicID, userID, template string) error
	SetRecommendationsTemplate(ctx context.Context, clinicID, userID, template string) error
	SetUserName(ctx context.Context, userID, last, first string) error
	Integration(ctx context.Context, clinicID string) (store.Integration, error)
	UpsertIntegration(ctx context.Context, in store.Integration) error
	DisableIntegration(ctx context.Context, clinicID string) error
	Audit(ctx context.Context, e store.Event) error
}

type Handler struct {
	db Store
	vm *VetManager
}

func NewHandler(db Store) *Handler { return &Handler{db: db} }

func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/settings", h.Get)
	r.Put("/v1/settings/profile", h.SetProfile)
	r.Put("/v1/settings/card-template", h.SetCardTemplate)
	r.Put("/v1/settings/recommendations-template", h.SetRecommendationsTemplate)
	r.Put("/v1/settings/vetmanager", h.SetVetManager)
	r.Delete("/v1/settings/vetmanager", h.DeleteVetManager)
}

type view struct {
	LastName  string `json:"last_name"`
	FirstName string `json:"first_name"`
	// The clinic's card template; empty when there is none.
	CardTemplate          string     `json:"card_template"`
	CardTemplateUpdatedAt *time.Time `json:"card_template_updated_at"`
	CardTemplateUpdatedBy string     `json:"card_template_updated_by,omitempty"`
	// The clinic's template of the recommendations; empty when there is none.
	RecommendationsTemplate string `json:"recommendations_template"`
	// The clinic's VetManager connection; the key is never sent back.
	VetManager *vmView `json:"vetmanager"`
}

func (h *Handler) view(ctx context.Context, user store.User) (view, error) {
	cs, err := h.db.ClinicSettings(ctx, user.ClinicID)
	if err != nil {
		return view{}, err
	}
	return view{
		LastName: user.LastName, FirstName: user.FirstName,
		CardTemplate: cs.CardTemplate, CardTemplateUpdatedAt: cs.UpdatedAt, CardTemplateUpdatedBy: cs.UpdatedByName,
		RecommendationsTemplate: cs.RecommendationsTemplate,
		VetManager:              h.vmView(ctx, user.ClinicID),
	}, nil
}

func (h *Handler) reply(w http.ResponseWriter, r *http.Request, user store.User) {
	v, err := h.view(r.Context(), user)
	if err != nil {
		slog.Error("read settings", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	h.reply(w, r, user)
}

// SetProfile changes the doctor's own name.
func (h *Handler) SetProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var body struct {
		LastName  string `json:"last_name"`
		FirstName string `json:"first_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {last_name, first_name}")
		return
	}
	last, first := strings.Join(strings.Fields(body.LastName), " "), strings.Join(strings.Fields(body.FirstName), " ")
	if last == "" || first == "" {
		httpx.WriteError(w, http.StatusBadRequest, "last_name and first_name are required")
		return
	}
	if utf8.RuneCountInString(last) > maxName || utf8.RuneCountInString(first) > maxName {
		httpx.WriteError(w, http.StatusBadRequest, "a name is too long")
		return
	}
	if err := h.db.SetUserName(r.Context(), user.ID, last, first); err != nil {
		slog.Error("set user name", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.audit(r, user, "profile_update", "user", user.ID, nil)
	user.LastName, user.FirstName, user.DisplayName = last, first, store.JoinName(last, first)
	h.reply(w, r, user)
}

// SetCardTemplate stores the clinic's template; an empty one removes it. Any
// doctor of the clinic may change it: it is the clinic's, not the doctor's.
func (h *Handler) SetCardTemplate(w http.ResponseWriter, r *http.Request) {
	h.setTemplate(w, r, h.db.SetCardTemplate, "card_template_update")
}

// SetRecommendationsTemplate stores the clinic's template of the
// recommendations; an empty one removes it.
func (h *Handler) SetRecommendationsTemplate(w http.ResponseWriter, r *http.Request) {
	h.setTemplate(w, r, h.db.SetRecommendationsTemplate, "recommendations_template_update")
}

func (h *Handler) setTemplate(w http.ResponseWriter, r *http.Request, set func(ctx context.Context, clinicID, userID, template string) error, action string) {
	user, _ := auth.UserFrom(r.Context())
	var body struct {
		Template string `json:"template"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {template}")
		return
	}
	// Line endings and trailing blanks from a pasted or loaded file do not belong in it.
	tpl := strings.TrimSpace(strings.ReplaceAll(body.Template, "\r\n", "\n"))
	if utf8.RuneCountInString(tpl) > store.MaxCardTemplate {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "the template is too long")
		return
	}
	err := set(r.Context(), user.ClinicID, user.ID, tpl)
	if errors.Is(err, store.ErrTooLong) {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "the template is too long")
		return
	}
	if err != nil {
		slog.Error("set template", "action", action, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// The text may hold a clinic's own wording: only its size is logged.
	h.audit(r, user, action, "clinic", user.ClinicID, map[string]any{"chars": utf8.RuneCountInString(tpl)})
	h.reply(w, r, user)
}

func (h *Handler) audit(r *http.Request, user store.User, action, entity, entityID string, details any) {
	err := h.db.Audit(context.WithoutCancel(r.Context()), store.Event{
		ClinicID: user.ClinicID, UserID: user.ID, Action: action, EntityType: entity, EntityID: entityID,
		IP: httpx.ClientIP(r), Details: details,
	})
	if err != nil {
		slog.Error("audit", "action", action, "error", err)
	}
}
