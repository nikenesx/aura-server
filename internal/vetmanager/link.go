package vetmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/store"
)

var (
	// ErrNotLinked: the doctor's Aura account is not linked to a VetManager employee.
	ErrNotLinked = errors.New("your account is not linked to vetmanager")
	// ErrForeignVisit: the visit is booked for another doctor.
	ErrForeignVisit = errors.New("this visit belongs to another doctor")
)

// Link is what an appointment keeps of its VetManager patient.
type Link struct {
	AdmissionID *int64
	PatientID   int64
	// Snapshot is the card.Patient header as JSON.
	Snapshot json.RawMessage
}

// Snapshot is the header of a patient the way a card wants it.
func Snapshot(p Pet) card.Patient {
	out := card.Patient{
		VMPatientID: p.ID, Name: p.Name, Species: p.Species, Breed: p.Breed, Sex: p.Sex, OwnerName: p.OwnerName,
	}
	if p.Birthday != nil {
		out.Birthday = p.Birthday.Format(dateLayout)
	}
	return out
}

// Link resolves the patient an appointment is about. With a visit id the visit
// must be the doctor's own and the patient is the visit's; with only a patient
// id any patient of the clinic will do (a walk-in with no booking).
func (g *Registry) Link(ctx context.Context, user store.User, admissionID, patientID int64) (Link, error) {
	c, err := g.For(ctx, user.ClinicID)
	if err != nil {
		return Link{}, err
	}
	var pet Pet
	var admission *int64
	switch {
	case admissionID != 0:
		if user.VMUserID == nil {
			return Link{}, ErrNotLinked
		}
		a, err := c.Admission(ctx, admissionID)
		if err != nil {
			return Link{}, err
		}
		if a.UserID != *user.VMUserID {
			return Link{}, ErrForeignVisit
		}
		pet = a.Pet
		if pet.ID == 0 {
			return Link{}, fmt.Errorf("%w: the visit has no patient", ErrNotFound)
		}
		admission = &admissionID
	case patientID != 0:
		pet, err = c.Pet(ctx, patientID)
		if err != nil {
			return Link{}, err
		}
		if pet.ID == 0 {
			pet.ID = patientID
		}
	default:
		return Link{}, ErrNotFound
	}
	snap := Snapshot(pet)
	raw, err := json.Marshal(snap)
	if err != nil {
		return Link{}, err
	}
	return Link{AdmissionID: admission, PatientID: pet.ID, Snapshot: raw}, nil
}

// DayBounds is [00:00, 24:00) of the given day in the clinic's time zone.
func (c *Client) DayBounds(day time.Time) (from, to time.Time) {
	y, m, d := day.Date()
	from = time.Date(y, m, d, 0, 0, 0, 0, c.loc)
	return from, from.AddDate(0, 0, 1)
}
