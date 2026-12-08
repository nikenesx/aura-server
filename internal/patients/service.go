// Package patients is the clinic's list of patients and the history that goes
// with each: the earlier appointments recorded in Aura, and the medical cards
// VetManager holds from before. The history is background for the card and its
// review, so that what the doctor and the owner leave unsaid at a repeat visit
// is not mistaken for something forgotten.
package patients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

// What goes into one history: the last few appointments from each source, and
// a size the prompt can afford (about 2,500 tokens of Russian text).
const (
	auraItems    = 3
	vmItems      = 5
	budgetRunes  = 7500
	historyReach = 2 * time.Second
)

// ErrNotFound means there is no such patient, here or in VetManager.
var ErrNotFound = errors.New("patient not found")

// ErrVMUnavailable means the patient could only come from VetManager and it did not answer.
var ErrVMUnavailable = errors.New("vetmanager is unavailable")

// Store is the part of the database the service uses.
type Store interface {
	Patient(ctx context.Context, clinicID, id string) (store.Patient, error)
	PatientByVMPet(ctx context.Context, clinicID, domain string, petID int64) (store.Patient, error)
	UpsertPatientByVMPet(ctx context.Context, p store.Patient) (store.Patient, error)
	SearchPatients(ctx context.Context, clinicID, query string, limit int) ([]store.PatientHit, error)
	PatientAppointments(ctx context.Context, patientID string, before time.Time, limit int) ([]store.Appointment, error)
	SaveHistory(ctx context.Context, id string, history json.RawMessage) error
	AdoptPatient(ctx context.Context, appointmentID, clinicID string, p store.Patient) (store.Patient, error)
}

// VM gives the clinic's VetManager client; vetmanager.ErrNotConnected when it has none.
type VM interface {
	For(ctx context.Context, clinicID, userID string) (*vetmanager.Client, error)
}

type Service struct {
	db Store
	// vm is nil when the server has no VetManager integration at all.
	vm VM
}

func NewService(db Store, vm VM) *Service { return &Service{db: db, vm: vm} }

// Ref names a patient: one of the clinic's own, or a VetManager pet that is not
// the clinic's patient yet.
type Ref struct {
	ID      string
	VMPetID int64
}

// Empty reports whether the ref names nobody.
func (r Ref) Empty() bool { return r.ID == "" && r.VMPetID == 0 }

// client is the doctor's VetManager client (their own account, else the
// clinic's), nil when there is none or it cannot be reached.
func (s *Service) client(ctx context.Context, clinicID, userID string) (*vetmanager.Client, error) {
	if s.vm == nil {
		return nil, vetmanager.ErrNotConnected
	}
	return s.vm.For(ctx, clinicID, userID)
}

// Resolve finds the patient a request names. A VetManager pet becomes the
// clinic's patient the first time it is picked.
func (s *Service) Resolve(ctx context.Context, clinicID, userID string, ref Ref) (store.Patient, error) {
	switch {
	case ref.ID != "":
		p, err := s.db.Patient(ctx, clinicID, ref.ID)
		if errors.Is(err, store.ErrNotFound) {
			return store.Patient{}, ErrNotFound
		}
		return p, err
	case ref.VMPetID != 0:
		// A pet id means something only inside one VetManager account: the doctor's.
		c, err := s.client(ctx, clinicID, userID)
		if err != nil {
			if errors.Is(err, vetmanager.ErrNotConnected) {
				return store.Patient{}, ErrNotFound
			}
			return store.Patient{}, fmt.Errorf("%w: %v", ErrVMUnavailable, err)
		}
		p, err := s.db.PatientByVMPet(ctx, clinicID, c.Domain(), ref.VMPetID)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return store.Patient{}, err
		}
		pet, err := c.Pet(ctx, ref.VMPetID)
		switch {
		case errors.Is(err, vetmanager.ErrNotFound):
			return store.Patient{}, ErrNotFound
		case err != nil:
			return store.Patient{}, fmt.Errorf("%w: %v", ErrVMUnavailable, err)
		}
		return s.db.UpsertPatientByVMPet(ctx, fromPet(clinicID, c.Domain(), ref.VMPetID, pet))
	}
	return store.Patient{}, ErrNotFound
}

func fromPet(clinicID, domain string, id int64, pet vetmanager.Pet) store.Patient {
	return store.Patient{
		ClinicID: clinicID, Name: pet.Name, Species: pet.Species, Breed: pet.Breed, Sex: pet.Sex,
		Birthday: pet.Birthday, OwnerName: pet.OwnerName, VMPetID: &id, VMDomain: domain,
	}
}

// Snapshot is the patient's header as a card keeps it.
func Snapshot(p store.Patient) card.Patient {
	out := card.Patient{ID: p.ID, Name: p.Name, Species: p.Species, Breed: p.Breed, Sex: p.Sex, OwnerName: p.OwnerName}
	if p.Birthday != nil {
		out.Birthday = p.Birthday.Format("2006-01-02")
	}
	return out
}

// History collects the patient's appointments before the given moment, the
// latest first. A VetManager that does not answer costs only its part: the
// history comes back marked Partial.
func (s *Service) History(ctx context.Context, userID string, p store.Patient, before time.Time) (*card.History, error) {
	earlier, err := s.db.PatientAppointments(ctx, p.ID, before, auraItems)
	if err != nil {
		return nil, err
	}
	h := &card.History{}
	days := map[string]bool{}
	for _, a := range earlier {
		c, err := card.Decode(a.Card)
		if err != nil {
			slog.Warn("history: stored card is unreadable; skipped", "id", a.ID, "error", err)
			continue
		}
		h.Items = append(h.Items, card.HistoryFromCard(c, a.ID, a.CreatedAt))
		days[day(a.CreatedAt)] = true
	}

	if p.VMPetID != nil {
		cards, err := s.vmHistory(ctx, userID, p, before)
		switch {
		case errors.Is(err, vetmanager.ErrNotConnected):
			// The clinic has no VetManager: nothing is missing.
		case err != nil:
			slog.Warn("history: vetmanager did not answer", "patient", p.ID, "error", err)
			h.Partial = true
		default:
			for _, it := range cards {
				// An appointment made in Aura may also be in VetManager: once is enough.
				if !days[day(it.At)] {
					h.Items = append(h.Items, it)
				}
			}
		}
	}
	sort.SliceStable(h.Items, func(i, j int) bool { return h.Items[i].At.After(h.Items[j].At) })
	h.Items = fit(h.Items, budgetRunes)
	return h, nil
}

func (s *Service) vmHistory(ctx context.Context, userID string, p store.Patient, before time.Time) ([]card.HistoryItem, error) {
	c, err := s.client(ctx, p.ClinicID, userID)
	if err != nil {
		return nil, err
	}
	// The pet lives in another VetManager account than this doctor's: nothing to read, nothing wrong.
	if c.Domain() != p.VMDomain {
		return nil, nil
	}
	// A doctor is waiting for the upload to start: VetManager gets little time.
	ctx, cancel := context.WithTimeout(ctx, historyReach)
	defer cancel()
	cards, err := c.MedicalCards(ctx, *p.VMPetID, vmItems)
	if err != nil {
		return nil, err
	}
	var out []card.HistoryItem
	for _, m := range cards {
		if !m.At.Before(before) {
			continue
		}
		it := card.HistoryItem{
			Source: card.HistoryVetManager, At: m.At,
			Diagnosis: card.Shorten(m.Diagnosis, 300), Note: card.Shorten(m.Description, 400),
		}
		if m.Recommendations != "" {
			it.Recommendations = []string{card.Shorten(m.Recommendations, 300)}
		}
		if m.WeightKg > 0 {
			it.Weight = fmt.Sprintf("%g кг", m.WeightKg)
		}
		out = append(out, it)
	}
	return out, nil
}

// day is the calendar day of t in the clinic's usual zone.
func day(t time.Time) string {
	return t.In(clinicZone).Format("2006-01-02")
}

var clinicZone = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Moscow"); err == nil {
		return l
	}
	return time.UTC
}()

// fit drops the oldest items until the rest fit the budget (in characters).
// The latest appointment is always kept: it is the one that matters most.
func fit(items []card.HistoryItem, budget int) []card.HistoryItem {
	total := 0
	for i, it := range items {
		total += it.Size()
		if total > budget && i > 0 {
			return items[:i]
		}
	}
	return items
}

// HistoryForCard gathers the history a card is about to be made with and keeps
// it with the appointment, so the doctor can see what was taken into account
// and the review works from the same facts. An appointment with no patient, or
// one the doctor chose to go without history, has none.
func (s *Service) HistoryForCard(ctx context.Context, a store.Appointment) (*card.History, error) {
	if a.PatientID == nil || a.HistoryOff {
		return nil, nil
	}
	p, err := s.db.Patient(ctx, a.ClinicID, *a.PatientID)
	if err != nil {
		return nil, err
	}
	h, err := s.History(ctx, a.UserID, p, a.CreatedAt)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if !h.Empty() {
		if raw, err = json.Marshal(h); err != nil {
			return nil, err
		}
	}
	if err := s.db.SaveHistory(ctx, a.ID, raw); err != nil {
		return nil, err
	}
	return h, nil
}

// Adopt makes the patient a finished card describes the patient of an
// appointment that was recorded without one: this is what "a new patient"
// comes to, and the next visit finds them by name. A card that names no pet
// adopts nobody.
func (s *Service) Adopt(ctx context.Context, a store.Appointment, cardJSON json.RawMessage) (store.Patient, error) {
	f := card.SummaryFields(cardJSON)
	return s.db.AdoptPatient(ctx, a.ID, a.ClinicID, store.Patient{
		Name: f["pet_name"], Species: f["species"], Breed: f["breed"], Sex: sexOf(f["sex"]), OwnerName: f["owner_name"],
	})
}

// sexOf turns the card's "М" / "Ж" into the patient record's own words.
func sexOf(card string) string {
	switch strings.ToLower(strings.TrimSpace(card)) {
	case "м", "самец", "male":
		return "male"
	case "ж", "самка", "female":
		return "female"
	}
	return ""
}
