package store

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nikenesx/aura-server/internal/card"
)

// Status is where an appointment is in the pipeline.
type Status string

const (
	// StatusUploading: the client is still sending parts to S3. Such rows are
	// hidden from the history list and never picked up by the worker.
	StatusUploading    Status = "uploading"
	StatusQueued       Status = "queued"
	StatusTranscribing Status = "transcribing"
	StatusRoles        Status = "roles"
	StatusWritingCard  Status = "writing_card"
	// StatusDone means the transcript is ready. The card is ready too unless
	// CardError says why it is not.
	StatusDone Status = "done"
	// StatusFailed means the transcript could not be made.
	StatusFailed Status = "failed"
)

type Appointment struct {
	ID         string
	ClinicID   string
	UserID     string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Filename   string
	AudioKey   string
	AudioBytes int64
	// UploadID is the S3 multipart upload while the status is uploading.
	UploadID    string
	ContentType string
	DurationSec float64
	Status      Status
	Progress    int
	Error       string
	// JSON documents; nil when not made yet.
	Transcript    json.RawMessage
	Roles         json.RawMessage
	Waveform      json.RawMessage
	CardGenerated json.RawMessage
	Card          json.RawMessage
	CardEditedAt  *time.Time
	CardError     string
	// Fields of the card kept in their own columns for the history list.
	PetName   string
	Species   string
	OwnerName string
	Diagnosis string
	// The VetManager visit and patient this recording belongs to, when linked.
	VMAdmissionID *int64
	VMPatientID   *int64
	// Patient is the header snapshot taken from VetManager when the appointment
	// started (content table; nil in the history list).
	Patient json.RawMessage
}

// The content columns are NULL in the history list: it never needs the bulk of a row.
const appointmentColumns = `a.id, a.clinic_id, a.user_id, a.created_at, a.updated_at, a.filename, a.audio_key, a.audio_bytes,
	COALESCE(a.duration_sec, 0), a.status, a.progress, a.error, %s, a.card_edited_at, a.card_error,
	COALESCE(a.upload_id, ''), a.content_type, COALESCE(a.pet_name, ''), COALESCE(a.species, ''),
	COALESCE(a.owner_name, ''), COALESCE(a.diagnosis, ''), a.vm_admission_id, a.vm_patient_id`

const (
	withContent = `c.transcript, c.roles, c.waveform, c.card_generated, c.card, c.patient`
	noContent   = `NULL::jsonb, NULL::jsonb, NULL::jsonb, NULL::jsonb, NULL::jsonb, NULL::jsonb`
)

func columns(content string) string {
	return strings.Replace(appointmentColumns, "%s", content, 1)
}

func scanAppointment(row pgx.Row) (Appointment, error) {
	var a Appointment
	var status string
	err := row.Scan(&a.ID, &a.ClinicID, &a.UserID, &a.CreatedAt, &a.UpdatedAt, &a.Filename, &a.AudioKey, &a.AudioBytes,
		&a.DurationSec, &status, &a.Progress, &a.Error,
		&a.Transcript, &a.Roles, &a.Waveform, &a.CardGenerated, &a.Card, &a.Patient,
		&a.CardEditedAt, &a.CardError, &a.UploadID, &a.ContentType, &a.PetName, &a.Species, &a.OwnerName, &a.Diagnosis,
		&a.VMAdmissionID, &a.VMPatientID)
	if err != nil {
		return Appointment{}, mapErr(err)
	}
	a.Status = Status(status)
	return a, nil
}

func collectAppointments(rows pgx.Rows) ([]Appointment, error) {
	defer rows.Close()
	out := []Appointment{}
	for rows.Next() {
		a, err := scanAppointment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CreateAppointment inserts a row and its empty content row. Status defaults to
// queued (a recording that is already in S3); pass StatusUploading with an
// UploadID for a direct upload. ID and CreatedAt default to a new id and now.
func (s *DB) CreateAppointment(ctx context.Context, a Appointment) error {
	if a.ID == "" {
		a.ID = NewID()
	}
	if a.Status == "" {
		a.Status = StatusQueued
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	if !validID(a.ClinicID) || !validID(a.UserID) {
		return ErrNotFound
	}
	var uploadID any
	if a.UploadID != "" {
		uploadID = a.UploadID
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO appointments (id, clinic_id, user_id, created_at, updated_at, filename, audio_key, audio_bytes,
			                           status, progress, upload_id, content_type, vm_admission_id, vm_patient_id)
			 VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, 0, $9, $10, $11, $12)`,
			a.ID, a.ClinicID, a.UserID, a.CreatedAt, a.Filename, a.AudioKey, a.AudioBytes, string(a.Status), uploadID, a.ContentType,
			a.VMAdmissionID, a.VMPatientID)
		if err != nil {
			return mapErr(err)
		}
		_, err = tx.Exec(ctx, `INSERT INTO appointment_content (appointment_id, patient) VALUES ($1, $2)`, a.ID, nullJSON(a.Patient))
		return mapErr(err)
	})
}

// TouchUpload keeps an unfinished upload alive: the sweeper only aborts the idle ones.
func (s *DB) TouchUpload(ctx context.Context, id, userID string) error {
	return s.exec(ctx, `UPDATE appointments SET updated_at = now() WHERE id = $1 AND user_id = $2 AND status = $3`,
		id, userID, string(StatusUploading))
}

// FinishUpload moves a finished upload into the queue. ErrNotFound when the
// appointment is not uploading (already queued, cancelled or someone else's).
func (s *DB) FinishUpload(ctx context.Context, id, userID string) error {
	return s.exec(ctx,
		`UPDATE appointments SET status = $1, upload_id = NULL, progress = 0, updated_at = now()
		 WHERE id = $2 AND user_id = $3 AND status = $4`,
		string(StatusQueued), id, userID, string(StatusUploading))
}

// DeleteUploading removes an appointment that never finished uploading. An
// empty userID matches any user (the sweeper).
func (s *DB) DeleteUploading(ctx context.Context, id, userID string) error {
	query := `DELETE FROM appointments WHERE id = $1 AND status = $2`
	args := []any{id, string(StatusUploading)}
	if userID != "" {
		query += ` AND user_id = $3`
		args = append(args, userID)
	}
	return s.exec(ctx, query, args...)
}

// StaleUploads lists uploads nobody has touched since before.
func (s *DB) StaleUploads(ctx context.Context, before time.Time) ([]Appointment, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+columns(noContent)+` FROM appointments a WHERE a.status = $1 AND a.updated_at < $2`,
		string(StatusUploading), before)
	if err != nil {
		return nil, err
	}
	return collectAppointments(rows)
}

// Appointment returns an appointment of the given user; any user's when userID is empty.
func (s *DB) Appointment(ctx context.Context, id, userID string) (Appointment, error) {
	if !validID(id) {
		return Appointment{}, ErrNotFound
	}
	query := `SELECT ` + columns(withContent) + `
		FROM appointments a LEFT JOIN appointment_content c ON c.appointment_id = a.id WHERE a.id = $1`
	args := []any{id}
	if userID != "" {
		if !validID(userID) {
			return Appointment{}, ErrNotFound
		}
		query += ` AND a.user_id = $2`
		args = append(args, userID)
	}
	return scanAppointment(s.pool.QueryRow(ctx, query, args...))
}

// ListAppointments returns a user's appointments newest first, older than
// before when it is set. It reads the appointments table only: the transcript
// and the card stay out of the history list.
func (s *DB) ListAppointments(ctx context.Context, userID string, before time.Time, limit int) ([]Appointment, error) {
	if !validID(userID) {
		return []Appointment{}, nil
	}
	query := `SELECT ` + columns(noContent) + ` FROM appointments a WHERE a.user_id = $1 AND a.status <> $2`
	args := []any{userID, string(StatusUploading)}
	if !before.IsZero() {
		query += ` AND a.created_at < $3`
		args = append(args, before)
	}
	args = append(args, limit)
	query += ` ORDER BY a.created_at DESC, a.id DESC LIMIT $` + strconv.Itoa(len(args))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return collectAppointments(rows)
}

// Next returns the oldest appointment in any of the given statuses, for the
// worker to pick up. ErrNotFound means there is nothing to do.
func (s *DB) Next(ctx context.Context, statuses ...Status) (Appointment, error) {
	names := make([]string, len(statuses))
	for i, st := range statuses {
		names[i] = string(st)
	}
	return scanAppointment(s.pool.QueryRow(ctx,
		`SELECT `+columns(withContent)+`
		 FROM appointments a LEFT JOIN appointment_content c ON c.appointment_id = a.id
		 WHERE a.status = ANY($1) ORDER BY a.created_at, a.id LIMIT 1`, names))
}

// ResetInterrupted puts appointments a restart cut off mid-transcription back
// in the queue. Card generation needs no reset: its status already says what
// to redo.
func (s *DB) ResetInterrupted(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE appointments SET status = $1, progress = 0, updated_at = now() WHERE status = $2`,
		string(StatusQueued), string(StatusTranscribing))
	return tag.RowsAffected(), err
}

func (s *DB) SetStatus(ctx context.Context, id string, status Status, progress int) error {
	return s.exec(ctx, `UPDATE appointments SET status = $2, progress = $3, updated_at = now() WHERE id = $1`,
		id, string(status), progress)
}

// SetProgress only moves progress forward, so a late or stale update never
// makes the bar jump back.
func (s *DB) SetProgress(ctx context.Context, id string, progress int) error {
	return s.exec(ctx,
		`UPDATE appointments SET progress = GREATEST(progress, $2::smallint), updated_at = now() WHERE id = $1`,
		id, progress)
}

func (s *DB) SaveTranscript(ctx context.Context, id string, transcript, waveform json.RawMessage, durationSec float64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := execOn(ctx, tx,
			`UPDATE appointment_content SET transcript = $2, waveform = $3, updated_at = now() WHERE appointment_id = $1`,
			id, nullJSON(transcript), nullJSON(waveform))
		if err != nil {
			return err
		}
		return execOn(ctx, tx, `UPDATE appointments SET duration_sec = $2, updated_at = now() WHERE id = $1`, id, durationSec)
	})
}

func (s *DB) SaveRoles(ctx context.Context, id string, roles json.RawMessage) error {
	return s.exec(ctx, `UPDATE appointment_content SET roles = $2, updated_at = now() WHERE appointment_id = $1`,
		id, nullJSON(roles))
}

// FinishCard stores the model's card and marks the appointment done.
func (s *DB) FinishCard(ctx context.Context, id string, cardJSON json.RawMessage) error {
	fields := card.SummaryFields(cardJSON)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := execOn(ctx, tx,
			`UPDATE appointment_content SET card_generated = $2, card = $2, updated_at = now() WHERE appointment_id = $1`,
			id, nullJSON(cardJSON))
		if err != nil {
			return err
		}
		return execOn(ctx, tx,
			`UPDATE appointments SET card_edited_at = NULL, card_error = '', status = $2, progress = 100, updated_at = now(),
			   pet_name = $3, species = $4, owner_name = $5, diagnosis = $6
			 WHERE id = $1`,
			id, string(StatusDone), nullStr(fields["pet_name"]), nullStr(fields["species"]),
			nullStr(fields["owner_name"]), nullStr(fields["diagnosis"]))
	})
}

// FailCard marks the appointment done without a card: the transcript stands.
func (s *DB) FailCard(ctx context.Context, id, message string) error {
	return s.exec(ctx,
		`UPDATE appointments SET card_error = $2, status = $3, progress = 100, updated_at = now() WHERE id = $1`,
		id, message, string(StatusDone))
}

// Fail marks the appointment failed: there is no transcript.
func (s *DB) Fail(ctx context.Context, id, message string) error {
	return s.exec(ctx, `UPDATE appointments SET error = $2, status = $3, updated_at = now() WHERE id = $1`,
		id, message, string(StatusFailed))
}

// SaveCardEdit stores the doctor's version of the card; the model's stays in
// card_generated. Every edit also lands in card_revisions and in the audit log,
// in the same transaction: an edit without its trace must not exist.
func (s *DB) SaveCardEdit(ctx context.Context, id, userID string, cardJSON json.RawMessage, ip string) error {
	if !validID(id) || !validID(userID) {
		return ErrNotFound
	}
	fields := card.SummaryFields(cardJSON)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var clinicID string
		err := tx.QueryRow(ctx,
			`UPDATE appointments SET card_edited_at = now(), updated_at = now(),
			   pet_name = $3, species = $4, owner_name = $5, diagnosis = $6
			 WHERE id = $1 AND user_id = $2
			   AND EXISTS (SELECT 1 FROM appointment_content c WHERE c.appointment_id = appointments.id AND c.card IS NOT NULL)
			 RETURNING clinic_id`,
			id, userID, nullStr(fields["pet_name"]), nullStr(fields["species"]),
			nullStr(fields["owner_name"]), nullStr(fields["diagnosis"])).Scan(&clinicID)
		if err != nil {
			return mapErr(err)
		}
		if err := execOn(ctx, tx,
			`UPDATE appointment_content SET card = $2, updated_at = now() WHERE appointment_id = $1`, id, nullJSON(cardJSON)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO card_revisions (appointment_id, user_id, card) VALUES ($1, $2, $3)`, id, userID, nullJSON(cardJSON)); err != nil {
			return err
		}
		return auditOn(ctx, tx, Event{
			ClinicID: clinicID, UserID: userID, Action: "card_edit", EntityType: "appointment", EntityID: id, IP: ip,
		})
	})
}

// RestartCard sends a finished appointment back for a new card. The doctor's
// edits are dropped when the new card arrives: they asked for a fresh one.
func (s *DB) RestartCard(ctx context.Context, id, userID string, progress int) error {
	return s.exec(ctx,
		`UPDATE appointments SET status = $3, progress = $4, card_error = '', updated_at = now()
		 WHERE id = $1 AND user_id = $2 AND status = $5
		   AND EXISTS (SELECT 1 FROM appointment_content c WHERE c.appointment_id = appointments.id AND c.transcript IS NOT NULL)`,
		id, userID, string(StatusWritingCard), progress, string(StatusDone))
}

// SetPatient links an appointment to a VetManager patient (and visit), or
// unlinks it when the ids and the snapshot are nil. The appointment must be the
// user's.
func (s *DB) SetPatient(ctx context.Context, id, userID string, admissionID, patientID *int64, patient json.RawMessage) error {
	if !validID(id) || !validID(userID) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := execOn(ctx, tx,
			`UPDATE appointments SET vm_admission_id = $3, vm_patient_id = $4, updated_at = now() WHERE id = $1 AND user_id = $2`,
			id, userID, admissionID, patientID)
		if err != nil {
			return err
		}
		return execOn(ctx, tx, `UPDATE appointment_content SET patient = $2, updated_at = now() WHERE appointment_id = $1`,
			id, nullJSON(patient))
	})
}

// SaveCardOnly replaces the stored card and the model's version with cardJSON
// without touching the edit history: the header from VetManager was applied to
// a card nobody has edited yet.
func (s *DB) SaveCardOnly(ctx context.Context, id string, cardJSON json.RawMessage) error {
	fields := card.SummaryFields(cardJSON)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := execOn(ctx, tx,
			`UPDATE appointment_content SET card_generated = $2, card = $2, updated_at = now() WHERE appointment_id = $1`,
			id, nullJSON(cardJSON))
		if err != nil {
			return err
		}
		return execOn(ctx, tx,
			`UPDATE appointments SET updated_at = now(), pet_name = $2, species = $3, owner_name = $4, diagnosis = $5 WHERE id = $1`,
			id, nullStr(fields["pet_name"]), nullStr(fields["species"]), nullStr(fields["owner_name"]), nullStr(fields["diagnosis"]))
	})
}

// AppointmentsByAdmission tells which VetManager visits the user has already
// recorded: visit id → appointment id. Unfinished uploads do not count.
func (s *DB) AppointmentsByAdmission(ctx context.Context, userID string, admissionIDs []int64) (map[int64]string, error) {
	out := map[int64]string{}
	if len(admissionIDs) == 0 || !validID(userID) {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ON (vm_admission_id) vm_admission_id, id FROM appointments
		 WHERE user_id = $1 AND vm_admission_id = ANY($2) AND status <> $3
		 ORDER BY vm_admission_id, created_at DESC`,
		userID, admissionIDs, string(StatusUploading))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var adm int64
		var id string
		if err := rows.Scan(&adm, &id); err != nil {
			return nil, err
		}
		out[adm] = id
	}
	return out, rows.Err()
}

func nullJSON(v json.RawMessage) any {
	if len(v) == 0 || strings.TrimSpace(string(v)) == "null" {
		return nil
	}
	return []byte(v)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
