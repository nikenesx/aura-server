package appointments

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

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
	// Text is the card by the template; the card's own text when it could not be laid out.
	Text string `json:"text"`
}

// TemplateText answers with the card laid out by the clinic's template. The
// result is kept per appointment and used again while neither the template nor
// the card changes. It never fails the copy: when the model cannot do it, the
// card's own text comes back with status "failed".
func (h *Handler) TemplateText(w http.ResponseWriter, r *http.Request) {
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
	if cs.CardTemplate == "" {
		httpx.WriteJSON(w, http.StatusOK, templateTextView{Status: layoutNone, Text: c.Text})
		return
	}

	transcript := card.TranscriptText(a.Transcript, a.Roles)
	hash := card.LayoutHash(cs.CardTemplate, c.Text, transcript)
	if got, text, err := h.db.TemplateText(r.Context(), a.ID); err == nil && got == hash {
		httpx.WriteJSON(w, http.StatusOK, templateTextView{Status: layoutReady, Text: text})
		return
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Warn("read stored template text", "id", a.ID, "error", err)
	}

	if h.Layout == nil {
		httpx.WriteJSON(w, http.StatusOK, templateTextView{Status: layoutFailed, Text: c.Text})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), layoutTimeout)
	defer cancel()
	text, err := h.Layout.Layout(ctx, cs.CardTemplate, c.Text, transcript)
	if err != nil {
		slog.Warn("lay card out by template", "id", a.ID, "error", err)
		httpx.WriteJSON(w, http.StatusOK, templateTextView{Status: layoutFailed, Text: c.Text})
		return
	}
	if err := h.db.SaveTemplateText(context.WithoutCancel(r.Context()), a.ID, hash, text); err != nil {
		slog.Warn("keep template text", "id", a.ID, "error", err)
	}
	httpx.WriteJSON(w, http.StatusOK, templateTextView{Status: layoutReady, Text: text})
}
