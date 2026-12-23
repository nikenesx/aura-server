package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Patient is an animal the clinic treats. VMPetID ties it to the clinic's
// VetManager, where the history from before Aura lives.
type Patient struct {
	ID        string
	ClinicID  string
	Name      string
	Species   string
	Breed     string
	Sex       string
	Birthday  *time.Time
	OwnerName string
	VMPetID   *int64
	// VMDomain is the VetManager account the pet belongs to; ids repeat between accounts.
	VMDomain  string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// PatientHit is a patient in the search list: what the doctor needs to pick the right one.
type PatientHit struct {
	Patient
	// Visits counts the finished appointments of the patient in Aura.
	Visits    int
	LastVisit *time.Time
}

const patientColumns = `p.id, p.clinic_id, p.name, p.species, p.breed, p.sex, p.birthday, p.owner_name, p.vm_pet_id, p.vm_domain, p.created_at, p.updated_at`

func scanPatient(row pgx.Row) (Patient, error) {
	var p Patient
	err := row.Scan(&p.ID, &p.ClinicID, &p.Name, &p.Species, &p.Breed, &p.Sex, &p.Birthday, &p.OwnerName, &p.VMPetID, &p.VMDomain,
		&p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return Patient{}, mapErr(err)
	}
	return p, nil
}

// CreatePatient adds a patient to the clinic.
func (s *DB) CreatePatient(ctx context.Context, p Patient) (Patient, error) {
	if !validID(p.ClinicID) {
		return Patient{}, ErrNotFound
	}
	return scanPatient(s.pool.QueryRow(ctx,
		`INSERT INTO patients AS p (clinic_id, name, species, breed, sex, birthday, owner_name, vm_pet_id, vm_domain)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING `+patientColumns,
		p.ClinicID, p.Name, p.Species, p.Breed, p.Sex, p.Birthday, p.OwnerName, p.VMPetID, p.VMDomain))
}

// UpsertPatientByVMPet returns the clinic's patient for a VetManager pet,
// creating it or refreshing its header from VetManager's.
func (s *DB) UpsertPatientByVMPet(ctx context.Context, p Patient) (Patient, error) {
	if !validID(p.ClinicID) || p.VMPetID == nil {
		return Patient{}, ErrNotFound
	}
	return scanPatient(s.pool.QueryRow(ctx,
		`INSERT INTO patients AS p (clinic_id, name, species, breed, sex, birthday, owner_name, vm_pet_id, vm_domain)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (clinic_id, vm_domain, vm_pet_id) WHERE vm_pet_id IS NOT NULL DO UPDATE SET
		   name = EXCLUDED.name, species = EXCLUDED.species, breed = EXCLUDED.breed, sex = EXCLUDED.sex,
		   birthday = EXCLUDED.birthday, owner_name = EXCLUDED.owner_name, updated_at = now()
		 RETURNING `+patientColumns,
		p.ClinicID, p.Name, p.Species, p.Breed, p.Sex, p.Birthday, p.OwnerName, p.VMPetID, p.VMDomain))
}

// Patient returns a patient of the clinic.
func (s *DB) Patient(ctx context.Context, clinicID, id string) (Patient, error) {
	if !validID(clinicID) || !validID(id) {
		return Patient{}, ErrNotFound
	}
	return scanPatient(s.pool.QueryRow(ctx,
		`SELECT `+patientColumns+` FROM patients p WHERE p.id = $1 AND p.clinic_id = $2`, id, clinicID))
}

// PatientByVMPet finds the clinic's patient for a VetManager pet.
func (s *DB) PatientByVMPet(ctx context.Context, clinicID, domain string, petID int64) (Patient, error) {
	if !validID(clinicID) {
		return Patient{}, ErrNotFound
	}
	return scanPatient(s.pool.QueryRow(ctx,
		`SELECT `+patientColumns+` FROM patients p WHERE p.clinic_id = $1 AND p.vm_domain = $2 AND p.vm_pet_id = $3`, clinicID, domain, petID))
}

// likePattern turns what the doctor typed into a LIKE pattern that matches it as a substring.
func likePattern(q string) string {
	q = strings.ToLower(strings.TrimSpace(q))
	q = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
	return "%" + q + "%"
}

// SearchPatients finds the clinic's patients by pet name or owner, the ones
// seen most recently first. An empty query lists the latest patients.
func (s *DB) SearchPatients(ctx context.Context, clinicID, query string, limit int) ([]PatientHit, error) {
	if !validID(clinicID) {
		return []PatientHit{}, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+patientColumns+`, COUNT(a.id), MAX(a.created_at)
		 FROM patients p
		 LEFT JOIN appointments a ON a.patient_id = p.id AND a.status = $2
		 WHERE p.clinic_id = $1 AND (lower(p.name) LIKE $3 OR lower(p.owner_name) LIKE $3)
		 GROUP BY p.id
		 ORDER BY MAX(a.created_at) DESC NULLS LAST, p.created_at DESC
		 LIMIT $4`,
		clinicID, string(StatusDone), likePattern(query), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PatientHit{}
	for rows.Next() {
		var h PatientHit
		err := rows.Scan(&h.ID, &h.ClinicID, &h.Name, &h.Species, &h.Breed, &h.Sex, &h.Birthday, &h.OwnerName, &h.VMPetID, &h.VMDomain,
			&h.CreatedAt, &h.UpdatedAt, &h.Visits, &h.LastVisit)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// PatientAppointments lists the patient's finished appointments with a card,
// newest first, made before the given moment. Only the card is read, not the
// transcript.
func (s *DB) PatientAppointments(ctx context.Context, patientID string, before time.Time, limit int) ([]Appointment, error) {
	if !validID(patientID) {
		return []Appointment{}, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+columns(cardOnlyContent)+`
		 FROM appointments a JOIN appointment_content c ON c.appointment_id = a.id
		 WHERE a.patient_id = $1 AND a.status = $2 AND c.card IS NOT NULL AND a.created_at < $3
		 ORDER BY a.created_at DESC, a.id DESC LIMIT $4`,
		patientID, string(StatusDone), before, limit)
	if err != nil {
		return nil, err
	}
	return collectAppointments(rows)
}

// SetPatient points an appointment at a patient (nil: none), switches its
// history off or on and stores the header snapshot and the history the card
// will be made with. The appointment must be the user's.
func (s *DB) SetPatient(ctx context.Context, id, userID string, patientID *string, historyOff bool, historyKeys []string, snapshot, history json.RawMessage) error {
	if !validID(id) || !validID(userID) {
		return ErrNotFound
	}
	if patientID != nil && !validID(*patientID) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE appointments SET patient_id = $3, history_off = $4, history_keys = $5, updated_at = now() WHERE id = $1 AND user_id = $2`,
			id, userID, patientID, historyOff, historyKeys)
		if err != nil {
			return mapErr(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return execOn(ctx, tx,
			`UPDATE appointment_content SET patient = $2, history = $3, updated_at = now() WHERE appointment_id = $1`,
			id, nullJSON(snapshot), nullJSON(history))
	})
}

// SaveHistory stores the history a card is about to be made with.
func (s *DB) SaveHistory(ctx context.Context, id string, history json.RawMessage) error {
	return s.exec(ctx, `UPDATE appointment_content SET history = $2, updated_at = now() WHERE appointment_id = $1`,
		id, nullJSON(history))
}

// AdoptPatient gives an appointment that was recorded without a patient the
// patient its card describes: an existing one of the clinic with the same pet
// name and owner, or a new one. Nothing happens when the appointment already
// has a patient, or the card names no pet. It returns the patient, or
// ErrNotFound when there was nothing to do.
func (s *DB) AdoptPatient(ctx context.Context, appointmentID, clinicID string, p Patient) (Patient, error) {
	p.Name, p.OwnerName = strings.TrimSpace(p.Name), strings.TrimSpace(p.OwnerName)
	if p.Name == "" || !validID(appointmentID) || !validID(clinicID) {
		return Patient{}, ErrNotFound
	}
	p.ClinicID = clinicID
	var out Patient
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var has bool
		if err := tx.QueryRow(ctx, `SELECT patient_id IS NOT NULL FROM appointments WHERE id = $1 FOR UPDATE`, appointmentID).Scan(&has); err != nil {
			return mapErr(err)
		}
		if has {
			return ErrNotFound
		}
		// Two cards may be made at once: visits of one new patient must not both
		// find nobody and register them twice.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('adopt:' || $1, 0))`, clinicID); err != nil {
			return err
		}
		var err error
		// A name alone is not enough to say two animals are one: it takes the owner too.
		if p.OwnerName != "" {
			out, err = scanPatient(tx.QueryRow(ctx,
				`SELECT `+patientColumns+` FROM patients p
				 WHERE p.clinic_id = $1 AND lower(p.name) = lower($2) AND lower(p.owner_name) = lower($3)
				 ORDER BY p.created_at LIMIT 1`, clinicID, p.Name, p.OwnerName))
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		if out.ID == "" {
			out, err = scanPatient(tx.QueryRow(ctx,
				`INSERT INTO patients AS p (clinic_id, name, species, breed, sex, birthday, owner_name)
				 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+patientColumns,
				clinicID, p.Name, p.Species, p.Breed, p.Sex, p.Birthday, p.OwnerName))
			if err != nil {
				return err
			}
		}
		return execOn(ctx, tx, `UPDATE appointments SET patient_id = $2 WHERE id = $1`, appointmentID, out.ID)
	})
	if err != nil {
		return Patient{}, err
	}
	return out, nil
}
