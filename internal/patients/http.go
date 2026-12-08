package patients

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
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

// Auditor records what a doctor looked up.
type Auditor interface {
	Audit(ctx context.Context, e store.Event) error
}

// Handler serves the patient search the doctor picks from.
type Handler struct {
	svc   *Service
	audit Auditor
}

func NewHandler(svc *Service, audit Auditor) *Handler { return &Handler{svc: svc, audit: audit} }

func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/patients", h.Search)
	r.Get("/v1/patients/visits", h.Visits)
}

const (
	searchLimit = 20
	vmSearchMin = 2
	vmSearchMax = 100
)

// hitView is one line of the picker. A patient already in Aura has an ID; one
// that only VetManager knows has a VMPetID, and becomes the clinic's patient
// when it is picked.
type hitView struct {
	ID          string     `json:"id,omitempty"`
	VMPetID     *int64     `json:"vm_pet_id,omitempty"`
	Name        string     `json:"name"`
	Species     string     `json:"species,omitempty"`
	Breed       string     `json:"breed,omitempty"`
	OwnerName   string     `json:"owner_name,omitempty"`
	Visits      int        `json:"visits"`
	LastVisitAt *time.Time `json:"last_visit_at,omitempty"`
}

// Search lists the clinic's patients matching ?query= (by pet name or owner),
// the latest seen first, and VetManager's pets that are not in Aura yet. With
// no query it lists the latest patients. When VetManager does not answer, the
// reply carries "vetmanager":"unavailable" and Aura's own patients.
func (h *Handler) Search(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if utf8.RuneCountInString(query) > vmSearchMax {
		httpx.WriteError(w, http.StatusBadRequest, "query is too long")
		return
	}
	limit := searchLimit
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, 50)
	}

	hits, err := h.svc.db.SearchPatients(r.Context(), user.ClinicID, query, limit)
	if err != nil {
		slog.Error("search patients", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	items := make([]hitView, 0, len(hits))
	for _, p := range hits {
		items = append(items, hitView{
			ID: p.ID, VMPetID: p.VMPetID, Name: p.Name, Species: p.Species, Breed: p.Breed, OwnerName: p.OwnerName,
			Visits: p.Visits, LastVisitAt: p.LastVisit,
		})
	}

	resp := map[string]any{}
	if query == "" || utf8.RuneCountInString(query) >= vmSearchMin {
		var (
			found  []hitView
			domain string
			err    error
		)
		if query == "" {
			// No query: whoever was at the clinic in the last three months.
			found, domain, err = h.recentVM(r.Context(), user.ClinicID, user.ID)
		} else {
			found, domain, err = h.searchVM(r.Context(), user.ClinicID, user.ID, query)
		}
		switch {
		case err == nil:
			// Pets already among the clinic's patients, in this doctor's VetManager account, are not offered twice.
			known := map[int64]bool{}
			for _, p := range hits {
				if p.VMPetID != nil && p.VMDomain == domain {
					known[*p.VMPetID] = true
				}
			}
			for _, f := range found {
				if f.VMPetID != nil && !known[*f.VMPetID] {
					items = append(items, f)
				}
			}
		case errors.Is(err, vetmanager.ErrNotConnected):
		default:
			slog.Warn("search patients: vetmanager did not answer", "error", err)
			resp["vetmanager"] = "unavailable"
		}
	}
	resp["items"] = items

	// What was typed may be a person's name: only how much was found is logged.
	err = h.audit.Audit(context.WithoutCancel(r.Context()), store.Event{
		ClinicID: user.ClinicID, UserID: user.ID, Action: "patient_search", EntityType: "clinic",
		EntityID: user.ClinicID, IP: httpx.ClientIP(r), Details: map[string]any{"results": len(items)},
	})
	if err != nil {
		slog.Error("audit", "action", "patient_search", "error", err)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) searchVM(ctx context.Context, clinicID, userID, query string) ([]hitView, string, error) {
	c, err := h.svc.client(ctx, clinicID, userID)
	if err != nil {
		return nil, "", err
	}
	found, err := c.Search(ctx, query, 10)
	if err != nil {
		return nil, "", err
	}
	var out []hitView
	for _, owner := range found {
		for _, pet := range owner.Pets {
			id := pet.ID
			out = append(out, hitView{VMPetID: &id, Name: pet.Name, Species: pet.Species, Breed: pet.Breed, OwnerName: owner.OwnerName})
		}
	}
	return out, c.Domain(), nil
}

// recentVM lists the pets that had a visit in VetManager in the last three months.
func (h *Handler) recentVM(ctx context.Context, clinicID, userID string) ([]hitView, string, error) {
	c, err := h.svc.client(ctx, clinicID, userID)
	if err != nil {
		return nil, "", err
	}
	now := time.Now()
	pets, err := c.RecentPatients(ctx, now.Add(-visitWindow), now.Add(24*time.Hour), recentMax)
	if err != nil {
		return nil, "", err
	}
	out := make([]hitView, 0, len(pets))
	for _, pet := range pets {
		id := pet.ID
		out = append(out, hitView{VMPetID: &id, Name: pet.Name, Species: pet.Species, Breed: pet.Breed, OwnerName: pet.OwnerName})
	}
	return out, c.Domain(), nil
}

// recentMax bounds the list of recent VetManager patients.
const recentMax = 100

// Visits lists a patient's appointments of the last three months, from Aura
// and VetManager, for the doctor to tick the ones the card should know about.
// The patient is ?id= (the clinic's own) or ?vm_pet_id= (a pet only
// VetManager has). A VetManager that does not answer shows as
// "vetmanager":"unavailable" beside what Aura has.
func (h *Handler) Visits(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var (
		p       *store.Patient
		vmPetID int64
	)
	switch id := r.URL.Query().Get("id"); {
	case id != "":
		found, err := h.svc.db.Patient(r.Context(), user.ClinicID, id)
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteErrorCode(w, http.StatusNotFound, "patient not found", "patient_not_found")
			return
		}
		if err != nil {
			slog.Error("read patient", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal error")
			return
		}
		p = &found
	default:
		n, err := strconv.ParseInt(r.URL.Query().Get("vm_pet_id"), 10, 64)
		if err != nil || n <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "?id= or ?vm_pet_id= is required")
			return
		}
		vmPetID = n
	}
	visits, partial, err := h.svc.Visits(r.Context(), user.ClinicID, user.ID, p, vmPetID, time.Now())
	if err != nil {
		slog.Error("list visits", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	resp := map[string]any{"items": visits}
	if visits == nil {
		resp["items"] = []Visit{}
	}
	if partial {
		resp["vetmanager"] = "unavailable"
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}
