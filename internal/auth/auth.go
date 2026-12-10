// Package auth signs doctors in and checks their session on every request.
//
// Sessions are opaque random tokens. Only their SHA-256 is stored, so a leaked
// database does not hand out working tokens, and logging out revokes at once.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/nikenesx/aura-server/internal/store"
)

var ErrInvalidCredentials = errors.New("invalid username or password")

// ErrInvalidInput is returned by CreateUser and SetPassword for input that
// breaks the rules; the message says which.
var ErrInvalidInput = errors.New("invalid input")

const (
	// BcryptCost is the work factor for new password hashes.
	BcryptCost = 12
	// MinPasswordLen and MaxPasswordLen are in bytes: bcrypt ignores everything past 72.
	MinPasswordLen = 10
	MaxPasswordLen = 72
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9._-]{3,64}$`)

type Users interface {
	UserByUsername(ctx context.Context, username string) (store.User, error)
	CreateUser(ctx context.Context, u store.User) (store.User, error)
	CreateSession(ctx context.Context, s store.Session) error
	SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (store.User, error)
	TouchSession(ctx context.Context, tokenHash []byte, ttl time.Duration, client store.Client) error
	DeleteSession(ctx context.Context, tokenHash []byte) error
	RecordLoginFailure(ctx context.Context, userID string) error
	RecordLoginSuccess(ctx context.Context, userID string) error
	SetPassword(ctx context.Context, userID, hash string) error
	Audit(ctx context.Context, e store.Event) error
}

// Meta says where a request came from, for the session and the audit log.
type Meta struct {
	IP        string
	UserAgent string
}

type Service struct {
	users Users
	ttl   time.Duration
	cost  int
	// decoy is checked against when the username is unknown, locked or switched
	// off, so every refusal takes as long as a wrong password and names cannot be probed.
	decoy []byte
}

// Option tunes a Service.
type Option func(*Service)

// WithBcryptCost sets the work factor. Only tests lower it.
func WithBcryptCost(cost int) Option {
	return func(s *Service) { s.cost = cost }
}

func NewService(users Users, ttl time.Duration, opts ...Option) (*Service, error) {
	s := &Service{users: users, ttl: ttl, cost: BcryptCost}
	for _, o := range opts {
		o(s)
	}
	decoy, err := bcrypt.GenerateFromPassword([]byte(uuid.NewString()), s.cost)
	if err != nil {
		return nil, err
	}
	s.decoy = decoy
	return s, nil
}

// NewUser is what CreateUser needs.
type NewUser struct {
	ClinicID    string
	Username    string
	DisplayName string
	Email       string
	Role        string
	Password    string
}

// CheckPassword enforces the password rules.
func CheckPassword(password string) error {
	if len(password) < MinPasswordLen || len(password) > MaxPasswordLen {
		return fmt.Errorf("%w: the password must be %d to %d bytes long", ErrInvalidInput, MinPasswordLen, MaxPasswordLen)
	}
	return nil
}

func normalizeUsername(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// CreateUser adds an account to a clinic.
func (s *Service) CreateUser(ctx context.Context, n NewUser) (store.User, error) {
	username := normalizeUsername(n.Username)
	if !usernamePattern.MatchString(username) {
		return store.User{}, fmt.Errorf("%w: the username must be 3 to 64 characters: a-z, 0-9, dot, dash, underscore", ErrInvalidInput)
	}
	switch n.Role {
	case store.RoleOwner, store.RoleAdmin, store.RoleDoctor:
	default:
		return store.User{}, fmt.Errorf("%w: the role must be owner, admin or doctor", ErrInvalidInput)
	}
	if err := CheckPassword(n.Password); err != nil {
		return store.User{}, err
	}
	name := strings.TrimSpace(n.DisplayName)
	if name == "" {
		name = username
	}
	if len([]rune(name)) > 200 {
		return store.User{}, fmt.Errorf("%w: the display name is too long", ErrInvalidInput)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(n.Password), s.cost)
	if err != nil {
		return store.User{}, err
	}
	return s.users.CreateUser(ctx, store.User{
		ClinicID:     n.ClinicID,
		Username:     username,
		PasswordHash: string(hash),
		DisplayName:  name,
		Email:        strings.TrimSpace(n.Email),
		Role:         n.Role,
	})
}

// SetPassword replaces a user's password and signs them out everywhere.
func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	if err := CheckPassword(password); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cost)
	if err != nil {
		return err
	}
	return s.users.SetPassword(ctx, userID, string(hash))
}

func (s *Service) Login(ctx context.Context, username, password string, meta Meta) (token string, user store.User, expires time.Time, err error) {
	user, err = s.users.UserByUsername(ctx, normalizeUsername(username))
	if errors.Is(err, store.ErrNotFound) {
		_ = bcrypt.CompareHashAndPassword(s.decoy, []byte(password))
		s.audit(ctx, store.Event{Action: "login_failed", IP: meta.IP, Details: map[string]string{"reason": "unknown_user"}})
		return "", store.User{}, time.Time{}, ErrInvalidCredentials
	}
	if err != nil {
		return "", store.User{}, time.Time{}, err
	}

	fail := func(reason string) (string, store.User, time.Time, error) {
		s.audit(ctx, store.Event{ClinicID: user.ClinicID, UserID: user.ID, Action: "login_failed", IP: meta.IP,
			Details: map[string]string{"reason": reason}})
		return "", store.User{}, time.Time{}, ErrInvalidCredentials
	}
	// A locked or switched-off account answers exactly like a wrong password.
	if !user.IsActive || user.Locked(time.Now()) {
		_ = bcrypt.CompareHashAndPassword(s.decoy, []byte(password))
		reason := "locked"
		if !user.IsActive {
			reason = "disabled"
		}
		return fail(reason)
	}
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil {
		if err := s.users.RecordLoginFailure(ctx, user.ID); err != nil {
			slog.Error("record login failure", "error", err)
		}
		return fail("bad_password")
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", store.User{}, time.Time{}, err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	now := time.Now()
	expires = now.Add(s.ttl)
	err = s.users.CreateSession(ctx, store.Session{
		TokenHash: hashToken(token), UserID: user.ID, CreatedAt: now, ExpiresAt: expires,
		IP: meta.IP, UserAgent: meta.UserAgent,
	})
	if err != nil {
		return "", store.User{}, time.Time{}, fmt.Errorf("create session: %w", err)
	}
	if err := s.users.RecordLoginSuccess(ctx, user.ID); err != nil {
		slog.Error("record login success", "error", err)
	}
	s.audit(ctx, store.Event{ClinicID: user.ClinicID, UserID: user.ID, Action: "login_ok", IP: meta.IP})
	return token, user, expires, nil
}

// Authenticate returns the user a live session token belongs to and records
// the use, with what the client says about itself.
func (s *Service) Authenticate(ctx context.Context, token string, client store.Client) (store.User, error) {
	if token == "" {
		return store.User{}, ErrInvalidCredentials
	}
	hash := hashToken(token)
	user, err := s.users.SessionUser(ctx, hash, time.Now())
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, ErrInvalidCredentials
	}
	if err != nil {
		return store.User{}, err
	}
	if err := s.users.TouchSession(ctx, hash, s.ttl, client); err != nil {
		slog.Warn("touch session", "error", err)
	}
	return user, nil
}

func (s *Service) Logout(ctx context.Context, token string, user store.User, meta Meta) error {
	err := s.users.DeleteSession(ctx, hashToken(token))
	s.audit(ctx, store.Event{ClinicID: user.ClinicID, UserID: user.ID, Action: "logout", IP: meta.IP})
	return err
}

// audit writes an event; a failure is logged and never fails the request.
func (s *Service) audit(ctx context.Context, e store.Event) {
	if err := s.users.Audit(context.WithoutCancel(ctx), e); err != nil {
		slog.Error("audit", "action", e.Action, "error", err)
	}
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
