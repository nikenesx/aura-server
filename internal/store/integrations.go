package store

import (
	"context"
	"time"
)

// KindVetManager is the only outside system so far.
const KindVetManager = "vetmanager"

// Integration is a clinic's connection to an outside system. APIKeyEnc is
// sealed by internal/secretbox: only the application, holding the key from the
// environment, can read it.
type Integration struct {
	ClinicID  string
	Kind      string
	Domain    string
	TimeZone  string
	APIKeyEnc []byte
	Enabled   bool
	UpdatedAt time.Time
}

// Integration returns the clinic's connection; ErrNotFound when it has none.
func (s *DB) Integration(ctx context.Context, clinicID string) (Integration, error) {
	if !validID(clinicID) {
		return Integration{}, ErrNotFound
	}
	var in Integration
	err := s.pool.QueryRow(ctx,
		`SELECT clinic_id, kind, domain, time_zone, api_key_enc, enabled, updated_at
		 FROM clinic_integrations WHERE clinic_id = $1`, clinicID).
		Scan(&in.ClinicID, &in.Kind, &in.Domain, &in.TimeZone, &in.APIKeyEnc, &in.Enabled, &in.UpdatedAt)
	if err != nil {
		return Integration{}, mapErr(err)
	}
	return in, nil
}

// UpsertIntegration saves a connection and switches it on.
func (s *DB) UpsertIntegration(ctx context.Context, in Integration) error {
	if !validID(in.ClinicID) {
		return ErrNotFound
	}
	if in.TimeZone == "" {
		in.TimeZone = "Europe/Moscow"
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO clinic_integrations (clinic_id, kind, domain, time_zone, api_key_enc)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (clinic_id) DO UPDATE SET
		   kind = EXCLUDED.kind, domain = EXCLUDED.domain, time_zone = EXCLUDED.time_zone,
		   api_key_enc = EXCLUDED.api_key_enc, enabled = true, updated_at = now()`,
		in.ClinicID, in.Kind, in.Domain, in.TimeZone, in.APIKeyEnc)
	return mapErr(err)
}

// DisableIntegration switches a connection off and forgets its key.
func (s *DB) DisableIntegration(ctx context.Context, clinicID string) error {
	if !validID(clinicID) {
		return ErrNotFound
	}
	return s.exec(ctx,
		`UPDATE clinic_integrations SET enabled = false, api_key_enc = ''::bytea, updated_at = now() WHERE clinic_id = $1`,
		clinicID)
}

// SetVMUser links a doctor to their id in VetManager, or unlinks with nil.
// ErrConflict when another account of the clinic already has that id.
func (s *DB) SetVMUser(ctx context.Context, userID string, vmUserID *int64) error {
	if !validID(userID) {
		return ErrNotFound
	}
	return s.exec(ctx, `UPDATE users SET vm_user_id = $2, updated_at = now() WHERE id = $1`, userID, vmUserID)
}

// UserByID returns an account by id.
func (s *DB) UserByID(ctx context.Context, id string) (User, error) {
	if !validID(id) {
		return User{}, ErrNotFound
	}
	return scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userColumns+` FROM users u JOIN clinics c ON c.id = u.clinic_id WHERE u.id = $1`, id))
}
