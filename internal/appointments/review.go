package appointments

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/review"
	"github.com/nikenesx/aura-server/internal/store"
)

// reviewView is a card review as the desktop app gets it.
type reviewView struct {
	ID       string             `json:"id"`
	Status   store.ReviewStatus `json:"status"`
	Progress int                `json:"progress"`
	// Mode says what the review was made from: full, card_only or rules_only.
	Mode string `json:"mode"`
	// Note says what is missing from a finished review, for instance that the
	// model was unavailable. Error says why a review failed.
	Note  string `json:"note,omitempty"`
	Error string `json:"error,omitempty"`
	// Stale means the card was changed after the review looked at it.
	Stale         bool          `json:"stale"`
	PromptVersion string        `json:"prompt_version"`
	CreatedAt     time.Time     `json:"created_at"`
	FinishedAt    *time.Time    `json:"finished_at"`
	Disclaimer    string        `json:"disclaimer"`
	Items         []review.Item `json:"items"`
}

// reviewBadge is what the appointment screen needs to draw a marker without a
// second request.
type reviewBadge struct {
	ID     string             `json:"id"`
	Status store.ReviewStatus `json:"status"`
	Stale  bool               `json:"stale"`
	Counts map[string]int     `json:"counts"`
}

func decodeItems(result json.RawMessage) []review.Item {
	var res review.Result
	_ = json.Unmarshal(result, &res)
	if res.Items == nil {
		return []review.Item{}
	}
	return res.Items
}

func makeReviewView(rv store.Review, cardHash string) reviewView {
	v := reviewView{
		ID: rv.ID, Status: rv.Status, Progress: rv.Progress, Mode: rv.Mode,
		Stale:         rv.CardHash != cardHash,
		PromptVersion: rv.PromptVersion, CreatedAt: rv.CreatedAt, FinishedAt: rv.FinishedAt,
		Disclaimer: review.Disclaimer,
		Items:      []review.Item{},
	}
	if rv.Status == store.ReviewFailed {
		v.Error = rv.Error
	} else {
		v.Note = rv.Error
	}
	v.Items = append(v.Items, decodeItems(rv.Result)...)
	return v
}

func makeReviewBadge(rv store.Review, cardHash string) *reviewBadge {
	b := &reviewBadge{ID: rv.ID, Status: rv.Status, Stale: rv.CardHash != cardHash,
		Counts: map[string]int{review.SeverityCritical: 0, review.SeverityWarning: 0, review.SeverityInfo: 0}}
	for _, it := range decodeItems(rv.Result) {
		b.Counts[it.Severity]++
	}
	return b
}

// reviewAllowed tells whether the clinic may ask for reviews: all may, unless
// the feature is limited to a few clinics while it is piloted.
func (h *Handler) reviewAllowed(clinicID string) bool {
	return len(h.ReviewClinics) == 0 || h.ReviewClinics[clinicID]
}

// RequestReview queues a review of the finished card. Asking again while one is
// still running returns that one.
func (h *Handler) RequestReview(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	if !h.worker.ReviewsEnabled() || !h.reviewAllowed(a.ClinicID) {
		httpx.WriteErrorCode(w, http.StatusServiceUnavailable, "card reviews are disabled", "reviews_disabled")
		return
	}
	if a.Status != store.StatusDone || a.CardError != "" || len(a.Card) == 0 {
		httpx.WriteErrorCode(w, http.StatusConflict, "the card is not ready yet", "card_not_ready")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	hash := review.CardHash(a.Card)
	rv, created, err := h.db.CreateReview(r.Context(), store.NewReview{
		AppointmentID: a.ID, ClinicID: a.ClinicID, UserID: user.ID,
		CardHash: hash, PromptVersion: review.PromptVersion, Model: h.ReviewModel,
	})
	if err != nil {
		slog.Error("create review", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if created {
		h.audit(r, user, "card_review_request", a.ID, map[string]string{"review_id": rv.ID})
		h.worker.NotifyReviews()
	}
	httpx.WriteJSON(w, http.StatusAccepted, makeReviewView(rv, hash))
}

// GetReview returns the appointment's latest review.
func (h *Handler) GetReview(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	rv, err := h.db.LatestReview(r.Context(), a.ID)
	if errors.Is(err, store.ErrNotFound) {
		httpx.WriteErrorCode(w, http.StatusNotFound, "no review yet", "no_review")
		return
	}
	if err != nil {
		slog.Error("get review", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, makeReviewView(rv, review.CardHash(a.Card)))
}
