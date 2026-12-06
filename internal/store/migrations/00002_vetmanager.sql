-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- A clinic's connection to an outside medical information system. The API key
-- is encrypted by the application (internal/secretbox); the database never sees it.
CREATE TABLE clinic_integrations (
  clinic_id   uuid PRIMARY KEY REFERENCES clinics(id) ON DELETE RESTRICT,
  kind        text NOT NULL CHECK (kind IN ('vetmanager')),
  domain      text NOT NULL CHECK (domain ~ '^[a-z0-9-]{1,63}$'),
  api_key_enc bytea NOT NULL,
  time_zone   text NOT NULL DEFAULT 'Europe/Moscow',
  enabled     boolean NOT NULL DEFAULT true,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

-- The doctor's own id in the outside system.
ALTER TABLE users ADD COLUMN vm_user_id bigint;
CREATE UNIQUE INDEX users_vm_user ON users (clinic_id, vm_user_id) WHERE vm_user_id IS NOT NULL;

-- Which VetManager visit and patient a recording belongs to.
ALTER TABLE appointments ADD COLUMN vm_admission_id bigint, ADD COLUMN vm_patient_id bigint;
CREATE INDEX appointments_vm_admission ON appointments (user_id, vm_admission_id) WHERE vm_admission_id IS NOT NULL;

-- Snapshot of the patient's header (name, species, breed, owner...) taken when
-- the appointment started. Never phones or addresses.
ALTER TABLE appointment_content ADD COLUMN patient jsonb;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    -- A debugging role must not read credentials, even encrypted ones.
    REVOKE ALL ON clinic_integrations FROM aura_readonly;
    GRANT SELECT (clinic_id, kind, domain, time_zone, enabled, created_at, updated_at)
      ON clinic_integrations TO aura_readonly;
    GRANT SELECT (vm_user_id) ON users TO aura_readonly;
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE aura.appointment_content DROP COLUMN IF EXISTS patient;
DROP INDEX IF EXISTS aura.appointments_vm_admission;
ALTER TABLE aura.appointments DROP COLUMN IF EXISTS vm_admission_id, DROP COLUMN IF EXISTS vm_patient_id;
DROP INDEX IF EXISTS aura.users_vm_user;
ALTER TABLE aura.users DROP COLUMN IF EXISTS vm_user_id;
DROP TABLE IF EXISTS aura.clinic_integrations;
-- +goose StatementEnd
