package vetmanager

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/store"
)

// HandlerStore is the part of the database the handlers use.
type HandlerStore interface {
	AppointmentsByAdmission(ctx context.Context, userID string, admissionIDs []int64) (map[int64]string, error)
	Audit(ctx context.Context, e store.Event) error
}

// Provider gives the clinic's VetManager client.
type Provider interface {
	For(ctx context.Context, clinicID string) (*Client, error)
	Enabled() bool
}

// Handler serves the doctor's view of VetManager: the schedule, patient search
// and a patient's record. Aura only passes data through; it keeps none.
type Handler struct {
	reg Provider
	db  HandlerStore
	now func() time.Time
}

func NewHandler(reg Provider, db HandlerStore) *Handler {
	return &Handler{reg: reg, db: db, now: time.Now}
}

func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/vetmanager/status", h.Status)
	r.Get("/v1/vetmanager/schedule", h.Schedule)
	r.Get("/v1/vetmanager/patients", h.Search)
	r.Get("/v1/vetmanager/patients/{id}", h.Patient)
}

// PatientView is a patient as the desktop app shows it.
type PatientView struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Species   string  `json:"species,omitempty"`
	Breed     string  `json:"breed,omitempty"`
	Sex       string  `json:"sex,omitempty"`
	Birthday  string  `json:"birthday,omitempty"`
	Age       string  `json:"age,omitempty"`
	WeightKg  float64 `json:"weight_kg,omitempty"`
	Note      string  `json:"note,omitempty"`
	OwnerName string  `json:"owner_name,omitempty"`
}

func patientView(p Pet, now time.Time) PatientView {
	v := PatientView{
		ID: p.ID, Name: p.Name, Species: p.Species, Breed: p.Breed, Sex: card.SexTitle(p.Sex),
		WeightKg: p.WeightKg, Note: Shorten(CleanText(p.Note), 500), OwnerName: p.OwnerName,
	}
	if p.Birthday != nil {
		v.Birthday = p.Birthday.Format(dateLayout)
		v.Age = card.AgeAt(*p.Birthday, now)
	}
	return v
}

// client finds the doctor's clinic client, or answers the request with the reason it cannot.
func (h *Handler) client(w http.ResponseWriter, r *http.Request) (*Client, store.User, bool) {
	user, _ := auth.UserFrom(r.Context())
	c, err := h.reg.For(r.Context(), user.ClinicID)
	if err != nil {
		WriteError(w, err)
		return nil, user, false
	}
	return c, user, true
}

// WriteError answers a request with the status that fits a VetManager error.
func WriteError(w http.ResponseWriter, err error) {
	status, code, msg := http.StatusBadGateway, "request_failed", "vetmanager request failed"
	switch {
	case errors.Is(err, ErrNotConnected):
		status, code, msg = http.StatusConflict, "not_connected", "vetmanager is not connected"
	case errors.Is(err, ErrNotLinked):
		status, code, msg = http.StatusConflict, "not_linked", "your account is not linked to vetmanager"
	case errors.Is(err, ErrForeignVisit):
		status, code, msg = http.StatusForbidden, "foreign_visit", "this visit belongs to another doctor"
	case errors.Is(err, ErrNotFound):
		status, code, msg = http.StatusNotFound, "not_found", "not found in vetmanager"
	case errors.Is(err, ErrUnauthorized):
		status, code, msg = http.StatusBadGateway, "key_rejected", "vetmanager rejected the clinic's api key"
	case errors.Is(err, ErrUnavailable):
		status, code, msg = http.StatusServiceUnavailable, "unavailable", "vetmanager is unavailable"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		status, code, msg = http.StatusServiceUnavailable, "unavailable", "vetmanager did not answer in time"
	default:
		slog.Error("vetmanager", "error", err)
	}
	// code is for the app to tell the cases apart; error is for logs and people.
	httpx.WriteJSON(w, status, map[string]string{"error": msg, "code": code})
}

// Status tells the app whether to show the VetManager tab at all.
func (h *Handler) Status(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	connected := false
	if h.reg.Enabled() {
		_, err := h.reg.For(r.Context(), user.ClinicID)
		// A passing failure still means the clinic has a connection.
		connected = err == nil || !errors.Is(err, ErrNotConnected)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"connected": connected, "linked": connected && user.VMUserID != nil})
}

type scheduleItem struct {
	AdmissionID   int64       `json:"admission_id"`
	At            time.Time   `json:"at"`
	DurationMin   int         `json:"duration_min"`
	Status        string      `json:"status"`
	Description   string      `json:"description,omitempty"`
	Patient       PatientView `json:"patient"`
	AppointmentID *string     `json:"appointment_id"`
}

// Schedule lists the signed-in doctor's visits on a day (?date=YYYY-MM-DD, today by default).
func (h *Handler) Schedule(w http.ResponseWriter, r *http.Request) {
	c, user, ok := h.client(w, r)
	if !ok {
		return
	}
	if user.VMUserID == nil {
		WriteError(w, ErrNotLinked)
		return
	}
	day := h.now().In(c.Location())
	if raw := r.URL.Query().Get("date"); raw != "" {
		t, err := time.ParseInLocation(dateLayout, raw, c.Location())
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
			return
		}
		day = t
	}
	from, to := c.DayBounds(day)
	visits, err := c.Admissions(r.Context(), *user.VMUserID, from, to)
	if err != nil {
		WriteError(w, err)
		return
	}
	ids := make([]int64, len(visits))
	for i, v := range visits {
		ids[i] = v.ID
	}
	recorded, err := h.db.AppointmentsByAdmission(r.Context(), user.ID, ids)
	if err != nil {
		slog.Error("appointments by admission", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	now := h.now()
	items := make([]scheduleItem, len(visits))
	for i, v := range visits {
		it := scheduleItem{
			AdmissionID: v.ID, At: v.At, DurationMin: int(v.Length / time.Minute), Status: v.Status,
			Description: Shorten(CleanText(v.Description), 500), Patient: patientView(v.Pet, now),
		}
		if id, ok := recorded[v.ID]; ok {
			it.AppointmentID = &id
		}
		items[i] = it
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"date": from.Format(dateLayout), "items": items})
}

type searchItem struct {
	Patient PatientView `json:"patient"`
}

// Search finds patients by pet name, owner's name or phone, for a visit nobody booked.
func (h *Handler) Search(w http.ResponseWriter, r *http.Request) {
	c, user, ok := h.client(w, r)
	if !ok {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if utf8.RuneCountInString(query) < 2 || len(query) > 100 {
		httpx.WriteError(w, http.StatusBadRequest, "query must be 2 to 100 characters")
		return
	}
	found, err := c.Search(r.Context(), query, 20)
	if err != nil {
		WriteError(w, err)
		return
	}
	now := h.now()
	items := []searchItem{}
	for _, owner := range found {
		for _, p := range owner.Pets {
			if p.ID != 0 {
				items = append(items, searchItem{Patient: patientView(p, now)})
			}
		}
	}
	// Who searched is logged, what for is not: a query may be a person's name or number.
	h.audit(r, user, "vetmanager_search", 0, map[string]any{"results": len(items)})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// Patient returns one patient's header. Visits and vaccinations will join it
// once their fields are confirmed against a clinic that has such records.
func (h *Handler) Patient(w http.ResponseWriter, r *http.Request) {
	c, user, ok := h.client(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "patient id must be a number")
		return
	}
	pet, err := c.Pet(r.Context(), id)
	if err != nil {
		WriteError(w, err)
		return
	}
	h.audit(r, user, "vetmanager_patient_view", id, nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"patient": patientView(pet, h.now())})
}

// audit records that a doctor read a patient's data. A failure is logged only:
// the request has been served.
func (h *Handler) audit(r *http.Request, user store.User, action string, patientID int64, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	if patientID != 0 {
		details["vm_patient_id"] = patientID
	}
	err := h.db.Audit(context.WithoutCancel(r.Context()), store.Event{
		ClinicID: user.ClinicID, UserID: user.ID, Action: action, EntityType: "vm_patient",
		IP: httpx.ClientIP(r), Details: details,
	})
	if err != nil {
		slog.Error("audit", "action", action, "error", err)
	}
}
