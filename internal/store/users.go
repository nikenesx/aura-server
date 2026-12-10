package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Roles a user can have.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleDoctor = "doctor"
)

// Failed logins in a row that lock an account, and for how long.
const (
	MaxFailedLogins = 10
	LockDuration    = 15 * time.Minute
)

// sessionTouchEvery bounds how often last_seen_at is written: the desktop polls
// once a second. A minute is still few writes, and fine enough for the admin
// dashboard to tell who has the app open (the app pings every 45 seconds).
const sessionTouchEvery = "1 minute"

type Clinic struct {
	ID         string
	Name       string
	CreatedAt  time.Time
	ArchivedAt *time.Time
}

type User struct {
	ID           string
	ClinicID     string
	ClinicName   string
	Username     string
	PasswordHash string
	DisplayName  string
	LastName     string
	FirstName    string
	Email        string
	Role         string
	IsActive     bool
	FailedLogins int
	LockedUntil  *time.Time
	LastLoginAt  *time.Time
	CreatedAt    time.Time
}

// Locked reports whether the account is locked at the given moment.
func (u User) Locked(now time.Time) bool {
	return u.LockedUntil != nil && u.LockedUntil.After(now)
}

// Session is what CreateSession stores.
type Session struct {
	TokenHash []byte // SHA-256 of the token
	UserID    string
	CreatedAt time.Time
	ExpiresAt time.Time
	IP        string // empty when unknown
	UserAgent string
}

const userColumns = `u.id, u.clinic_id, c.name, u.username::text, u.password_hash, u.display_name, u.last_name, u.first_name, COALESCE(u.email::text, ''),
	u.role, u.is_active, u.failed_logins, u.locked_until, u.last_login_at, u.created_at`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.ClinicID, &u.ClinicName, &u.Username, &u.PasswordHash, &u.DisplayName, &u.LastName, &u.FirstName, &u.Email,
		&u.Role, &u.IsActive, &u.FailedLogins, &u.LockedUntil, &u.LastLoginAt, &u.CreatedAt)
	if err != nil {
		return User{}, mapErr(err)
	}
	return u, nil
}

func (s *DB) CreateClinic(ctx context.Context, name string) (Clinic, error) {
	c := Clinic{ID: NewID(), Name: name}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO clinics (id, name) VALUES ($1, $2) RETURNING created_at`, c.ID, name).Scan(&c.CreatedAt)
	if err != nil {
		return Clinic{}, mapErr(err)
	}
	return c, nil
}

func (s *DB) ListClinics(ctx context.Context) ([]Clinic, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, created_at, archived_at FROM clinics ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Clinic{}
	for rows.Next() {
		var c Clinic
		if err := rows.Scan(&c.ID, &c.Name, &c.CreatedAt, &c.ArchivedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreateUser adds an account. ErrConflict when the username or email is taken;
// ErrNotFound when the clinic does not exist.
func (s *DB) CreateUser(ctx context.Context, u User) (User, error) {
	if u.ID == "" {
		u.ID = NewID()
	}
	var email any
	if u.Email != "" {
		email = u.Email
	}
	if !validID(u.ClinicID) {
		return User{}, ErrNotFound
	}
	last, first := SplitName(u.DisplayName)
	u.LastName, u.FirstName = last, first
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users (id, clinic_id, username, password_hash, display_name, last_name, first_name, email, role)
		 SELECT $1, c.id, $3, $4, $5, $6, $7, $8, $9 FROM clinics c WHERE c.id = $2 AND c.archived_at IS NULL
		 RETURNING created_at`,
		u.ID, u.ClinicID, u.Username, u.PasswordHash, u.DisplayName, last, first, email, u.Role).Scan(&u.CreatedAt)
	if err != nil {
		return User{}, mapErr(err)
	}
	u.IsActive = true
	return u, nil
}

// UserByUsername finds an account for login; the name is case-insensitive.
func (s *DB) UserByUsername(ctx context.Context, username string) (User, error) {
	return scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userColumns+` FROM users u JOIN clinics c ON c.id = u.clinic_id WHERE u.username = $1`, username))
}

// ListUsers lists accounts, of one clinic when clinicID is not empty.
func (s *DB) ListUsers(ctx context.Context, clinicID string) ([]User, error) {
	query := `SELECT ` + userColumns + ` FROM users u JOIN clinics c ON c.id = u.clinic_id`
	var args []any
	if clinicID != "" {
		if !validID(clinicID) {
			return []User{}, nil
		}
		query += ` WHERE u.clinic_id = $1`
		args = append(args, clinicID)
	}
	rows, err := s.pool.Query(ctx, query+` ORDER BY u.created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *DB) CreateSession(ctx context.Context, sess Session) error {
	var ip any
	if sess.IP != "" {
		ip = sess.IP
	}
	var ua any
	if sess.UserAgent != "" {
		ua = truncate(sess.UserAgent, 512)
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, last_seen_at, ip, user_agent)
		 VALUES ($1, $2, $3, $4, $3, $5, $6)`,
		sess.TokenHash, sess.UserID, sess.CreatedAt, sess.ExpiresAt, ip, ua)
	return mapErr(err)
}

// SessionUser returns the owner of a session that has not expired at now, as
// long as the account is active and its clinic is not archived.
func (s *DB) SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (User, error) {
	return scanUser(s.pool.QueryRow(ctx,
		`SELECT `+userColumns+`
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 JOIN clinics c ON c.id = u.clinic_id
		 WHERE s.token_hash = $1 AND s.expires_at > $2 AND u.is_active AND c.archived_at IS NULL`,
		tokenHash, now))
}

// Client is what the desktop app says about itself in its request headers.
// Empty fields come from older apps and leave what is stored alone.
type Client struct {
	Version  string
	Platform string
}

// TouchSession records activity and moves the session's end to ttl from now
// (never earlier): a session in use does not run out. At most once per
// sessionTouchEvery, unless the app's version changed: otherwise polling would
// turn into a stream of writes.
func (s *DB) TouchSession(ctx context.Context, tokenHash []byte, ttl time.Duration, client Client) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions SET last_seen_at = now(),
		        expires_at = GREATEST(expires_at, now() + $2 * interval '1 second'),
		        app_version = COALESCE($3, app_version), platform = COALESCE($4, platform)
		 WHERE token_hash = $1 AND (last_seen_at < now() - interval '`+sessionTouchEvery+`'
		                            OR ($3::text IS NOT NULL AND app_version IS DISTINCT FROM $3))`,
		tokenHash, ttl.Seconds(), nullStr(truncate(client.Version, 32)), nullStr(truncate(client.Platform, 16)))
	return err
}

func (s *DB) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}

func (s *DB) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, now)
	return err
}

// DeleteUserSessions signs a user out everywhere and reports how many sessions it ended.
func (s *DB) DeleteUserSessions(ctx context.Context, userID string) (int64, error) {
	if !validID(userID) {
		return 0, ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
	return tag.RowsAffected(), err
}

// RecordLoginFailure counts a wrong password and locks the account for
// LockDuration once MaxFailedLogins fail in a row.
func (s *DB) RecordLoginFailure(ctx context.Context, userID string) error {
	return s.exec(ctx,
		`UPDATE users SET
		   failed_logins = failed_logins + 1,
		   locked_until = CASE WHEN failed_logins + 1 >= $2 THEN now() + make_interval(secs => $3) ELSE locked_until END,
		   updated_at = now()
		 WHERE id = $1`, userID, MaxFailedLogins, LockDuration.Seconds())
}

// RecordLoginSuccess clears the failure counter and notes the login time.
func (s *DB) RecordLoginSuccess(ctx context.Context, userID string) error {
	return s.exec(ctx,
		`UPDATE users SET failed_logins = 0, locked_until = NULL, last_login_at = now(), updated_at = now() WHERE id = $1`, userID)
}

// SetPassword replaces the password hash and signs the user out everywhere, in one transaction.
func (s *DB) SetPassword(ctx context.Context, userID, hash string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := execOn(ctx, tx,
			`UPDATE users SET password_hash = $2, password_changed_at = now(), failed_logins = 0, locked_until = NULL,
			 updated_at = now() WHERE id = $1`, userID, hash)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
		return err
	})
}

// SetActive switches an account on or off. Switching it off also ends its sessions.
func (s *DB) SetActive(ctx context.Context, userID string, active bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := execOn(ctx, tx, `UPDATE users SET is_active = $2, updated_at = now() WHERE id = $1`, userID, active); err != nil {
			return err
		}
		if active {
			return nil
		}
		_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
		return err
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Do not cut a multi-byte character in half.
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
