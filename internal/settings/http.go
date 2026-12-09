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
	CardTemplates(ctx context.Context, clinicID string) ([]store.CardTemplate, error)
	CreateCardTemplate(ctx context.Context, clinicID, userID, label, body string) (store.CardTemplate, error)
	UpdateCardTemplate(ctx context.Context, clinicID, userID, id, label, body string, makeDefault bool) error
	DeleteCardTemplate(ctx context.Context, clinicID, id string) error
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
	r.Post("/v1/settings/card-templates", h.CreateCardTemplate)
	r.Put("/v1/settings/card-templates/{tid}", h.UpdateCardTemplate)
	r.Delete("/v1/settings/card-templates/{tid}", h.DeleteCardTemplate)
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
	// The clinic's card templates, the default one first.
	CardTemplates []templateView `json:"card_templates"`
	// The clinic's template of the recommendations; empty when there is none.
	RecommendationsTemplate string `json:"recommendations_template"`
	// The clinic's VetManager connection; the key is never sent back.
	VetManager *vmView `json:"vetmanager"`
}

type templateView struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	Text      string    `json:"text"`
	IsDefault bool      `json:"is_default"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

func (h *Handler) view(ctx context.Context, user store.User) (view, error) {
	cs, err := h.db.ClinicSettings(ctx, user.ClinicID)
	if err != nil {
		return view{}, err
	}
	list, err := h.db.CardTemplates(ctx, user.ClinicID)
	if err != nil {
		return view{}, err
	}
	tpls := make([]templateView, 0, len(list))
	for _, t := range list {
		tpls = append(tpls, templateView{ID: t.ID, Label: t.Label, Text: t.Body, IsDefault: t.IsDefault, UpdatedAt: t.UpdatedAt, UpdatedBy: t.UpdatedByName})
	}
	return view{
		CardTemplates: tpls,
		LastName:      user.LastName, FirstName: user.FirstName,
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

type templateBody struct {
	Label     string `json:"label"`
	Text      string `json:"text"`
	IsDefault bool   `json:"is_default"`
}

func readTemplate(w http.ResponseWriter, r *http.Request) (templateBody, bool) {
	var body templateBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {label, text}")
		return body, false
	}
	body.Label = strings.Join(strings.Fields(body.Label), " ")
	body.Text = strings.TrimSpace(strings.ReplaceAll(body.Text, "\r\n", "\n"))
	switch {
	case body.Label == "" || body.Text == "":
		httpx.WriteError(w, http.StatusBadRequest, "label and text are required")
		return body, false
	case utf8.RuneCountInString(body.Label) > store.MaxTemplateLabel:
		httpx.WriteError(w, http.StatusBadRequest, "the label is too long")
		return body, false
	case utf8.RuneCountInString(body.Text) > store.MaxCardTemplate:
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "the template is too long")
		return body, false
	}
	return body, true
}

// templateError answers a store error of a template change.
func templateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "no such template")
	case errors.Is(err, store.ErrTooMany):
		httpx.WriteError(w, http.StatusConflict, "the clinic has as many templates as it may")
	case errors.Is(err, store.ErrTooLong):
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "the template is too long")
	case errors.Is(err, store.ErrInvalid):
		httpx.WriteError(w, http.StatusBadRequest, "label and text are required")
	default:
		slog.Error("change card template", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
	}
}

// CreateCardTemplate adds a card template to the clinic; is_default makes it the default.
func (h *Handler) CreateCardTemplate(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	body, ok := readTemplate(w, r)
	if !ok {
		return
	}
	t, err := h.db.CreateCardTemplate(r.Context(), user.ClinicID, user.ID, body.Label, body.Text)
	if err == nil && body.IsDefault && !t.IsDefault {
		err = h.db.UpdateCardTemplate(r.Context(), user.ClinicID, user.ID, t.ID, t.Label, t.Body, true)
	}
	if err != nil {
		templateError(w, err)
		return
	}
	h.audit(r, user, "card_template_create", "clinic", user.ClinicID, map[string]any{"template_id": t.ID, "chars": utf8.RuneCountInString(body.Text)})
	h.reply(w, r, user)
}

// UpdateCardTemplate changes a template's label and text, and makes it the
// default when is_default is set.
func (h *Handler) UpdateCardTemplate(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	body, ok := readTemplate(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "tid")
	if err := h.db.UpdateCardTemplate(r.Context(), user.ClinicID, user.ID, id, body.Label, body.Text, body.IsDefault); err != nil {
		templateError(w, err)
		return
	}
	h.audit(r, user, "card_template_update", "clinic", user.ClinicID, map[string]any{"template_id": id, "chars": utf8.RuneCountInString(body.Text)})
	h.reply(w, r, user)
}

// DeleteCardTemplate removes a template from the clinic.
func (h *Handler) DeleteCardTemplate(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	id := chi.URLParam(r, "tid")
	if err := h.db.DeleteCardTemplate(r.Context(), user.ClinicID, id); err != nil {
		templateError(w, err)
		return
	}
	h.audit(r, user, "card_template_delete", "clinic", user.ClinicID, map[string]any{"template_id": id})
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
