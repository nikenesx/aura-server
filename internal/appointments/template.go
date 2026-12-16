package appointments

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/store"
)

// layoutTimeout bounds one laying out: a doctor waits for it with the copy button.
const layoutTimeout = 90 * time.Second

// Statuses of a template-text reply.
const (
	layoutNone   = "no_template" // the clinic has no template: copy the card as it is
	layoutReady  = "ready"
	layoutFailed = "failed" // the model did not answer: copy the card as it is
)

type templateTextView struct {
	Status string `json:"status"`
	// Text is the card by the template; the card's own text when it could not be
	// laid out. Apps from before the blocks show it.
	Text string `json:"text"`
	// Doc is the same block by block, each with the phrases it came from. Without
	// a template, and when the model failed, it is our own form.
	Doc *card.Doc `json:"doc"`
	// TemplateID is the card template the text was laid out by (empty for the
	// recommendations, and when there is no template).
	TemplateID string `json:"template_id,omitempty"`
}

func validUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// SetCardTemplate chooses the clinic's card template the appointment's final
// card is laid out by: {"id": "..."}; null goes back to the default one.
func (h *Handler) SetCardTemplate(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	var req struct {
		ID *string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {\"id\"}")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	if req.ID != nil {
		// CardTemplateFor falls back to the default: only an exact match is the clinic's template.
		if t, err := h.db.CardTemplateFor(r.Context(), user.ClinicID, req.ID); err != nil || !validUUID(*req.ID) || t.ID != *req.ID {
			httpx.WriteError(w, http.StatusNotFound, "no such template")
			return
		}
	}
	if err := h.db.SetAppointmentCardTemplate(r.Context(), user.ClinicID, a.ID, req.ID); err != nil {
		slog.Error("set card template of an appointment", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.audit(r, user, "appointment_card_template", a.ID, map[string]any{"template_id": req.ID})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"card_template_id": req.ID})
}

// TemplateText answers with the card laid out by the clinic's template. The
// result is kept per appointment and used again while neither the template nor
// the card changes. It never fails the copy: when the model cannot do it, the
// card's own text comes back with status "failed".
func (h *Handler) TemplateText(w http.ResponseWriter, r *http.Request) {
	h.layOut(w, r, layoutKind{
		kind: card.KindCard,
		template: func(ctx context.Context, a store.Appointment, _ store.ClinicSettings) (string, string, error) {
			t, err := h.db.CardTemplateFor(ctx, a.ClinicID, a.CardTemplateID)
			if errors.Is(err, store.ErrNotFound) {
				return "", "", nil
			}
			return t.ID, t.Body, err
		},
		plain: func(c *card.Card) string { return c.Text },
		get:   h.db.TemplateText,
		save:  h.db.SaveTemplateText,
	})
}

// RecommendationsText answers with the recommendations for the owner laid out
// by the clinic's recommendations template. Without one (status "no_template")
// it is our own card, from the fields. Kept and reused like TemplateText.
func (h *Handler) RecommendationsText(w http.ResponseWriter, r *http.Request) {
	h.layOut(w, r, layoutKind{
		kind: card.KindRecommendations,
		template: func(_ context.Context, _ store.Appointment, cs store.ClinicSettings) (string, string, error) {
			return "", cs.RecommendationsTemplate, nil
		},
		plain: card.Render,
		get:   h.db.RecommendationsText,
		save:  h.db.SaveRecommendationsText,
	})
}

// layoutKind is one text laid out by one of the clinic's templates.
type layoutKind struct {
	kind string
	// template is the id (when it has one) and the text of the template.
	template func(context.Context, store.Appointment, store.ClinicSettings) (id, body string, err error)
	// plain is the text for older apps when there is no template or the model fails.
	plain func(*card.Card) string
	get   func(ctx context.Context, appointmentID string) (store.LaidOut, error)
	save  func(ctx context.Context, appointmentID string, l store.LaidOut) error
}

func (h *Handler) layOut(w http.ResponseWriter, r *http.Request, k layoutKind) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	if len(a.Card) == 0 {
		httpx.WriteError(w, http.StatusConflict, "the card is not ready yet")
		return
	}
	c, err := card.Decode(a.Card)
	if err != nil {
		slog.Error("decode stored card", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	cs, err := h.db.ClinicSettings(r.Context(), user.ClinicID)
	if err != nil {
		slog.Error("read clinic settings", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	templateID, template, err := k.template(r.Context(), a, cs)
	if err != nil {
		slog.Error("read card template", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	answer := func(status, text string, d *card.Doc) {
		v := templateTextView{Status: status, Text: text, Doc: d}
		if status != layoutNone {
			v.TemplateID = templateID
		}
		httpx.WriteJSON(w, http.StatusOK, v)
	}
	if template == "" {
		answer(layoutNone, k.plain(c), card.OwnDoc(c, k.kind))
		return
	}

	lines, roles := card.TranscriptPhrases(a.Transcript, a.Roles)
	req := card.LayoutRequest{Kind: k.kind, Template: template, Card: c, Lines: lines, Roles: roles}
	hash := req.Hash()
	switch got, err := k.get(r.Context(), a.ID); {
	case err == nil && got.Hash == hash:
		var d card.Doc
		if err := json.Unmarshal(got.Doc, &d); err == nil {
			answer(layoutReady, got.Text, &d)
			return
		}
		slog.Warn("stored laid-out text is unreadable; making it again", "kind", k.kind, "id", a.ID)
	case err != nil && !errors.Is(err, store.ErrNotFound):
		slog.Warn("read stored laid-out text", "kind", k.kind, "id", a.ID, "error", err)
	}

	if h.Layout == nil {
		answer(layoutFailed, k.plain(c), card.OwnDoc(c, k.kind))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), layoutTimeout)
	defer cancel()
	d, err := h.Layout.Layout(ctx, req)
	if err != nil {
		slog.Warn("lay out by template", "kind", k.kind, "id", a.ID, "error", err)
		answer(layoutFailed, k.plain(c), card.OwnDoc(c, k.kind))
		return
	}
	text := d.Text()
	raw, err := json.Marshal(d)
	if err == nil {
		err = k.save(context.WithoutCancel(r.Context()), a.ID, store.LaidOut{Hash: hash, Text: text, Doc: raw})
	}
	if err != nil {
		slog.Warn("keep laid-out text", "kind", k.kind, "id", a.ID, "error", err)
	}
	answer(layoutReady, text, d)
}
