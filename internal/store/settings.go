package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxCardTemplate is the longest card template a clinic may keep, in characters.
const MaxCardTemplate = 20000

// ClinicSettings is what a clinic has set for all its doctors.
type ClinicSettings struct {
	CardTemplate string
	// RecommendationsTemplate lays out the recommendations for the owner; empty:
	// our own card is given instead.
	RecommendationsTemplate string
	UpdatedAt               *time.Time
	UpdatedByName           string
}

// SplitName splits "Иванова Мария Петровна" into the last name (the first word)
// and the rest.
func SplitName(display string) (last, first string) {
	display = strings.TrimSpace(display)
	last, first, _ = strings.Cut(display, " ")
	return last, strings.TrimSpace(first)
}

// JoinName is the display name made of a doctor's two names.
func JoinName(last, first string) string {
	return strings.TrimSpace(strings.TrimSpace(last) + " " + strings.TrimSpace(first))
}

// ClinicSettings reads the clinic's settings; a clinic that never set anything
// has the zero value. CardTemplate is the clinic's default card template (the
// templates themselves are in CardTemplates).
func (s *DB) ClinicSettings(ctx context.Context, clinicID string) (ClinicSettings, error) {
	var cs ClinicSettings
	if !validID(clinicID) {
		return cs, ErrNotFound
	}
	err := s.pool.QueryRow(ctx,
		`SELECT cs.recommendations_template, cs.updated_at, COALESCE(u.display_name, '')
		 FROM clinic_settings cs LEFT JOIN users u ON u.id = cs.updated_by
		 WHERE cs.clinic_id = $1`, clinicID).Scan(&cs.RecommendationsTemplate, &cs.UpdatedAt, &cs.UpdatedByName)
	if err = mapErr(err); err != nil && err != ErrNotFound {
		return ClinicSettings{}, err
	}
	switch t, err := s.CardTemplateFor(ctx, clinicID, nil); {
	case err == nil:
		cs.CardTemplate = t.Body
		cs.UpdatedAt, cs.UpdatedByName = &t.UpdatedAt, t.UpdatedByName
	case err != ErrNotFound:
		return ClinicSettings{}, err
	}
	return cs, nil
}

// SetCardTemplate is how apps before several templates change the clinic's
// template: it changes the default one, adds it ("Общий") when there is none,
// and an empty one removes it.
func (s *DB) SetCardTemplate(ctx context.Context, clinicID, userID, template string) error {
	if utf8.RuneCountInString(template) > MaxCardTemplate {
		return ErrTooLong
	}
	t, err := s.CardTemplateFor(ctx, clinicID, nil)
	switch {
	case err == ErrNotFound && template == "":
		return nil
	case err == ErrNotFound:
		_, err = s.CreateCardTemplate(ctx, clinicID, userID, "Общий", template)
		return err
	case err != nil:
		return err
	case template == "":
		return s.DeleteCardTemplate(ctx, clinicID, t.ID)
	default:
		return s.UpdateCardTemplate(ctx, clinicID, userID, t.ID, t.Label, template, false)
	}
}

// SetRecommendationsTemplate stores the clinic's recommendations template; an
// empty one removes it.
func (s *DB) SetRecommendationsTemplate(ctx context.Context, clinicID, userID, template string) error {
	if utf8.RuneCountInString(template) > MaxCardTemplate {
		return ErrTooLong
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO clinic_settings (clinic_id, recommendations_template, updated_by, updated_at)
		 VALUES ($1, $2, $3, now())
		 ON CONFLICT (clinic_id) DO UPDATE
		 SET recommendations_template = EXCLUDED.recommendations_template, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		clinicID, template, userID)
	return mapErr(err)
}

// SetUserName changes a doctor's name. display_name follows.
func (s *DB) SetUserName(ctx context.Context, userID, last, first string) error {
	last, first = strings.TrimSpace(last), strings.TrimSpace(first)
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET last_name = $2, first_name = $3, display_name = $4, updated_at = now() WHERE id = $1`,
		userID, last, first, JoinName(last, first))
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// LaidOut is a text laid out by a clinic's template, with the hash of what it
// was made from. Doc is the same text block by block (card.Doc).
type LaidOut struct {
	Hash string
	Text string
	Doc  json.RawMessage
}

// TemplateText is the card laid out by the template. ErrNotFound when there is
// none, or only one from before the blocks were kept.
func (s *DB) TemplateText(ctx context.Context, appointmentID string) (LaidOut, error) {
	return s.laidOut(ctx, `SELECT hash, text, doc FROM template_texts WHERE appointment_id = $1 AND doc IS NOT NULL`, appointmentID)
}

// SaveTemplateText keeps the laid-out card of an appointment.
func (s *DB) SaveTemplateText(ctx context.Context, appointmentID string, l LaidOut) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO template_texts (appointment_id, hash, text, doc) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (appointment_id) DO UPDATE
		 SET hash = EXCLUDED.hash, text = EXCLUDED.text, doc = EXCLUDED.doc, created_at = now()`,
		appointmentID, l.Hash, l.Text, l.Doc)
	return mapErr(err)
}

// RecommendationsText is the recommendations laid out by the clinic's template.
// ErrNotFound as for TemplateText.
func (s *DB) RecommendationsText(ctx context.Context, appointmentID string) (LaidOut, error) {
	return s.laidOut(ctx, `SELECT hash, text, doc FROM recommendation_texts WHERE appointment_id = $1 AND doc IS NOT NULL`, appointmentID)
}

// SaveRecommendationsText keeps the laid-out recommendations of an appointment.
func (s *DB) SaveRecommendationsText(ctx context.Context, appointmentID string, l LaidOut) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO recommendation_texts (appointment_id, hash, text, doc) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (appointment_id) DO UPDATE
		 SET hash = EXCLUDED.hash, text = EXCLUDED.text, doc = EXCLUDED.doc, created_at = now()`,
		appointmentID, l.Hash, l.Text, l.Doc)
	return mapErr(err)
}

func (s *DB) laidOut(ctx context.Context, query, appointmentID string) (LaidOut, error) {
	var l LaidOut
	err := s.pool.QueryRow(ctx, query, appointmentID).Scan(&l.Hash, &l.Text, &l.Doc)
	return l, mapErr(err)
}
