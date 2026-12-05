package store

import (
	"context"
	"encoding/json"
	"net/netip"
)

// Event is one line of the audit log: who did what to which record.
type Event struct {
	ClinicID   string
	UserID     string // empty for the CLI and for unknown users
	Action     string // login_ok, login_failed, logout, card_edit, card_regenerate, audio_access, ...
	EntityType string
	EntityID   string
	IP         string
	Details    any // anything JSON-encodable, or nil
}

// Audit appends an event to the audit log. The caller decides whether a failure
// matters; most requests only log it.
func (s *DB) Audit(ctx context.Context, e Event) error {
	return auditOn(ctx, s.pool, e)
}

func auditOn(ctx context.Context, x execer, e Event) error {
	var details []byte
	if e.Details != nil {
		raw, err := json.Marshal(e.Details)
		if err != nil {
			return err
		}
		details = raw
	}
	var ip *netip.Addr
	if addr, err := netip.ParseAddr(e.IP); err == nil {
		ip = &addr
	}
	_, err := x.Exec(ctx,
		`INSERT INTO audit_log (clinic_id, user_id, action, entity_type, entity_id, ip, details)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		uuidOrNil(e.ClinicID), uuidOrNil(e.UserID), e.Action, nullStr(e.EntityType), uuidOrNil(e.EntityID), ip, details)
	return err
}

// uuidOrNil gives NULL for an empty or malformed id.
func uuidOrNil(id string) any {
	if !validID(id) {
		return nil
	}
	return id
}
