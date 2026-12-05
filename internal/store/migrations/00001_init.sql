-- +goose Up
-- +goose StatementBegin

-- Everything lives in schema "aura". The schema itself is created by
-- deploy/postgres/roles.sql (it needs a superuser and sets the owner); the
-- IF NOT EXISTS below only keeps a bare database usable.
CREATE SCHEMA IF NOT EXISTS aura;
SET LOCAL search_path = aura;

-- Trusted extension: the database owner may create it. Case-insensitive logins.
CREATE EXTENSION IF NOT EXISTS citext WITH SCHEMA aura;

-- Design notes
--  * Statuses are text + CHECK, not ENUM: a CHECK is easy to extend in a later migration.
--  * Keys are uuidv7 (PG 18): the Go code generates them too, so they are time-ordered
--    and an index on them stays local.
--  * Foreign keys to clinics and users are RESTRICT. An account is never deleted, it is
--    switched off (is_active = false); otherwise the history of its appointments would go.
--  * No updated_at triggers: every UPDATE in the Go code sets updated_at = now().

CREATE TABLE clinics (
  id          uuid PRIMARY KEY DEFAULT uuidv7(),
  name        text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now(),
  archived_at timestamptz
);

CREATE TABLE users (
  id                  uuid PRIMARY KEY DEFAULT uuidv7(),
  clinic_id           uuid NOT NULL REFERENCES clinics(id) ON DELETE RESTRICT,
  username            citext NOT NULL UNIQUE CHECK (username ~ '^[a-z0-9._-]{3,64}$'),
  password_hash       text NOT NULL,
  display_name        text NOT NULL CHECK (length(display_name) BETWEEN 1 AND 200),
  email               citext UNIQUE,
  role                text NOT NULL CHECK (role IN ('owner','admin','doctor')),
  is_active           boolean NOT NULL DEFAULT true,
  failed_logins       integer NOT NULL DEFAULT 0,
  locked_until        timestamptz,
  last_login_at       timestamptz,
  password_changed_at timestamptz NOT NULL DEFAULT now(),
  created_at          timestamptz NOT NULL DEFAULT now(),
  updated_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX users_clinic ON users (clinic_id);

CREATE TABLE sessions (
  token_hash   bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),  -- sha256 of the token, not hex
  user_id      uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,
  last_seen_at timestamptz NOT NULL DEFAULT now(),
  ip           inet,
  user_agent   text CHECK (length(user_agent) <= 512)
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires ON sessions (expires_at);

-- The "hot" narrow row: status and progress change about once a second while an
-- appointment is processed. fillfactor and no index on updated_at/progress keep
-- those updates HOT (no index maintenance, no table growth).
CREATE TABLE appointments (
  id             uuid PRIMARY KEY DEFAULT uuidv7(),
  clinic_id      uuid NOT NULL REFERENCES clinics(id) ON DELETE RESTRICT,
  user_id        uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  status         text NOT NULL CHECK (status IN ('uploading','queued','transcribing','roles','writing_card','done','failed')),
  progress       smallint NOT NULL DEFAULT 0 CHECK (progress BETWEEN 0 AND 100),
  filename       text NOT NULL,
  audio_key      text NOT NULL UNIQUE,
  audio_bytes    bigint NOT NULL CHECK (audio_bytes > 0),
  content_type   text NOT NULL DEFAULT '',
  upload_id      text,
  duration_sec   double precision,
  error          text NOT NULL DEFAULT '',
  card_error     text NOT NULL DEFAULT '',
  card_edited_at timestamptz,
  -- Columns for the history list (and later search). Written by Go whenever the
  -- card is saved, so the list never parses card JSON.
  pet_name   text,
  species    text,
  owner_name text,
  diagnosis  text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT upload_id_only_while_uploading CHECK ((status = 'uploading') = (upload_id IS NOT NULL))
) WITH (fillfactor = 80);
CREATE INDEX appointments_user_history ON appointments (user_id, created_at DESC) WHERE status <> 'uploading';
CREATE INDEX appointments_clinic_created ON appointments (clinic_id, created_at DESC);
CREATE INDEX appointments_work ON appointments (status, created_at)
  WHERE status IN ('queued','transcribing','roles','writing_card','uploading');

-- The heavy JSON documents, 1:1, kept apart so they do not bloat the hot row or the list.
CREATE TABLE appointment_content (
  appointment_id uuid PRIMARY KEY REFERENCES appointments(id) ON DELETE CASCADE,
  transcript     jsonb,
  waveform       jsonb,
  roles          jsonb,
  card_generated jsonb,   -- what the model wrote
  card           jsonb,   -- what the doctor sees and edits
  updated_at     timestamptz NOT NULL DEFAULT now()
);

-- Every edit of the card by a doctor: the history of a medical document.
CREATE TABLE card_revisions (
  id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  appointment_id uuid NOT NULL REFERENCES appointments(id) ON DELETE CASCADE,
  user_id        uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  card           jsonb NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX card_revisions_appointment ON card_revisions (appointment_id, created_at);

-- Append-only: the application role may only INSERT and SELECT (see the grants below).
CREATE TABLE audit_log (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at          timestamptz NOT NULL DEFAULT now(),
  clinic_id   uuid,
  user_id     uuid,
  action      text NOT NULL,   -- login_ok, login_failed, logout, card_edit, card_regenerate, audio_access,
                               -- upload_create, upload_complete, user_create, user_disable, password_reset ...
  entity_type text,
  entity_id   uuid,
  ip          inet,
  details     jsonb
);
CREATE INDEX audit_user_at ON audit_log (user_id, at DESC);
CREATE INDEX audit_entity ON audit_log (entity_id) WHERE entity_id IS NOT NULL;

-- Per-table exceptions to the default privileges set in deploy/postgres/roles.sql
-- (aura_app gets SELECT/INSERT/UPDATE/DELETE on everything the owner creates).
-- Guarded: a development database may not have these roles.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_app') THEN
    REVOKE UPDATE, DELETE, TRUNCATE ON audit_log FROM aura_app;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    -- A debugging role must not read credentials.
    REVOKE ALL ON sessions FROM aura_readonly;
    REVOKE SELECT ON users FROM aura_readonly;
    GRANT SELECT (id, clinic_id, username, display_name, email, role, is_active, failed_logins,
                  locked_until, last_login_at, password_changed_at, created_at, updated_at)
      ON users TO aura_readonly;
  END IF;
END
$$;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS aura.audit_log, aura.card_revisions, aura.appointment_content,
  aura.appointments, aura.sessions, aura.users, aura.clinics;
-- +goose StatementEnd
