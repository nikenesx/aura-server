package store

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// MaxCardTemplates is how many card templates a clinic may keep.
const MaxCardTemplates = 20

// MaxTemplateLabel is the longest label of a card template, in characters.
const MaxTemplateLabel = 60

// ErrInvalid means a required value is empty.
var ErrInvalid = errors.New("invalid")

// ErrTooMany means a clinic already has as many templates as it may.
var ErrTooMany = errors.New("too many")

// CardTemplate is one of the clinic's card templates. The default one is
// offered first and lays out an appointment that has none chosen.
type CardTemplate struct {
	ID            string
	Label         string
	Body          string
	IsDefault     bool
	UpdatedAt     time.Time
	UpdatedByName string
}

const cardTemplateColumns = `t.id, t.label, t.body, t.is_default, t.updated_at, COALESCE(u.display_name, '')`

func scanCardTemplate(row pgx.Row) (CardTemplate, error) {
	var t CardTemplate
	err := row.Scan(&t.ID, &t.Label, &t.Body, &t.IsDefault, &t.UpdatedAt, &t.UpdatedByName)
	return t, mapErr(err)
}

func checkTemplate(label, body string) error {
	if strings.TrimSpace(label) == "" || strings.TrimSpace(body) == "" {
		return ErrInvalid
	}
	if utf8.RuneCountInString(label) > MaxTemplateLabel || utf8.RuneCountInString(body) > MaxCardTemplate {
		return ErrTooLong
	}
	return nil
}

// CardTemplates lists the clinic's card templates, the default one first, then
// in the order they were added.
func (s *DB) CardTemplates(ctx context.Context, clinicID string) ([]CardTemplate, error) {
	out := []CardTemplate{}
	if !validID(clinicID) {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+cardTemplateColumns+` FROM card_templates t LEFT JOIN users u ON u.id = t.updated_by
		 WHERE t.clinic_id = $1 ORDER BY t.is_default DESC, t.created_at, t.id`, clinicID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanCardTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, mapErr(rows.Err())
}

// CardTemplateFor is the template an appointment is laid out by: the chosen one
// when it is still the clinic's, otherwise the default one. ErrNotFound when
// the clinic has none.
func (s *DB) CardTemplateFor(ctx context.Context, clinicID string, id *string) (CardTemplate, error) {
	if !validID(clinicID) {
		return CardTemplate{}, ErrNotFound
	}
	if id != nil && validID(*id) {
		t, err := scanCardTemplate(s.pool.QueryRow(ctx,
			`SELECT `+cardTemplateColumns+` FROM card_templates t LEFT JOIN users u ON u.id = t.updated_by
			 WHERE t.clinic_id = $1 AND t.id = $2`, clinicID, *id))
		if !errors.Is(err, ErrNotFound) {
			return t, err
		}
	}
	return scanCardTemplate(s.pool.QueryRow(ctx,
		`SELECT `+cardTemplateColumns+` FROM card_templates t LEFT JOIN users u ON u.id = t.updated_by
		 WHERE t.clinic_id = $1 ORDER BY t.is_default DESC, t.created_at, t.id LIMIT 1`, clinicID))
}

// CreateCardTemplate adds a template; the clinic's first one is its default.
func (s *DB) CreateCardTemplate(ctx context.Context, clinicID, userID, label, body string) (CardTemplate, error) {
	if err := checkTemplate(label, body); err != nil {
		return CardTemplate{}, err
	}
	if !validID(clinicID) {
		return CardTemplate{}, ErrNotFound
	}
	var id string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One clinic's templates are changed one at a time.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('card_templates:' || $1))`, clinicID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM card_templates WHERE clinic_id = $1`, clinicID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxCardTemplates {
			return ErrTooMany
		}
		id = NewID()
		_, err := tx.Exec(ctx,
			`INSERT INTO card_templates (id, clinic_id, label, body, is_default, updated_by) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, clinicID, label, body, n == 0, userID)
		return err
	})
	if err != nil {
		return CardTemplate{}, mapErr(err)
	}
	return s.CardTemplateFor(ctx, clinicID, &id)
}

// UpdateCardTemplate changes a template's label and text; makeDefault makes it
// the clinic's default (a default is never unset this way: another one is made
// default instead).
func (s *DB) UpdateCardTemplate(ctx context.Context, clinicID, userID, id, label, body string, makeDefault bool) error {
	if err := checkTemplate(label, body); err != nil {
		return err
	}
	if !validID(clinicID) || !validID(id) {
		return ErrNotFound
	}
	return mapErr(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('card_templates:' || $1))`, clinicID); err != nil {
			return err
		}
		if makeDefault {
			if _, err := tx.Exec(ctx,
				`UPDATE card_templates SET is_default = false WHERE clinic_id = $1 AND is_default AND id <> $2`, clinicID, id); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx,
			`UPDATE card_templates SET label = $3, body = $4, updated_by = $5, updated_at = now(),
			        is_default = is_default OR $6
			 WHERE clinic_id = $1 AND id = $2`, clinicID, id, label, body, userID, makeDefault)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	}))
}

// DeleteCardTemplate removes a template. Appointments laid out by it go back to
// the default one; when it was the default, the oldest other one takes its place.
func (s *DB) DeleteCardTemplate(ctx context.Context, clinicID, id string) error {
	if !validID(clinicID) || !validID(id) {
		return ErrNotFound
	}
	return mapErr(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('card_templates:' || $1))`, clinicID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM card_templates WHERE clinic_id = $1 AND id = $2`, clinicID, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return ensureDefault(ctx, tx, clinicID)
	}))
}

// ensureDefault makes the oldest template the default when none is.
func ensureDefault(ctx context.Context, tx pgx.Tx, clinicID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE card_templates SET is_default = true
		 WHERE id = (SELECT id FROM card_templates WHERE clinic_id = $1 ORDER BY created_at, id LIMIT 1)
		   AND NOT EXISTS (SELECT 1 FROM card_templates WHERE clinic_id = $1 AND is_default)`, clinicID)
	return err
}

// SetAppointmentCardTemplate chooses the template an appointment is laid out
// by; nil (or one that is not the clinic's) goes back to the default.
func (s *DB) SetAppointmentCardTemplate(ctx context.Context, clinicID, appointmentID string, templateID *string) error {
	if !validID(clinicID) || !validID(appointmentID) {
		return ErrNotFound
	}
	if templateID != nil && !validID(*templateID) {
		templateID = nil
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE appointments SET card_template_id =
		   (SELECT id FROM card_templates WHERE clinic_id = $1 AND id = $3), updated_at = now()
		 WHERE clinic_id = $1 AND id = $2`, clinicID, appointmentID, templateID)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
