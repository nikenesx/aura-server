-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- A doctor's own VetManager account. It wins over the clinic's connection, so
-- two doctors of one clinic can work in two VetManager accounts.
CREATE TABLE user_integrations (
  user_id     uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  kind        text NOT NULL CHECK (kind IN ('vetmanager')),
  domain      text NOT NULL CHECK (domain ~ '^[a-z0-9-]{1,63}$'),
  api_key_enc bytea NOT NULL,
  time_zone   text NOT NULL DEFAULT 'Europe/Moscow',
  enabled     boolean NOT NULL DEFAULT true,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

-- Pet ids are only unique within one VetManager account: a patient is known by
-- the account (its domain) and the pet's id there.
ALTER TABLE patients ADD COLUMN vm_domain text NOT NULL DEFAULT '';
UPDATE patients p SET vm_domain = i.domain
  FROM clinic_integrations i WHERE i.clinic_id = p.clinic_id AND p.vm_pet_id IS NOT NULL;
DROP INDEX patients_vm_pet;
CREATE UNIQUE INDEX patients_vm_pet ON patients (clinic_id, vm_domain, vm_pet_id) WHERE vm_pet_id IS NOT NULL;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    REVOKE ALL ON user_integrations FROM aura_readonly;
    GRANT SELECT (user_id, kind, domain, time_zone, enabled, created_at, updated_at)
      ON user_integrations TO aura_readonly;
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS aura.patients_vm_pet;
CREATE UNIQUE INDEX patients_vm_pet ON aura.patients (clinic_id, vm_pet_id) WHERE vm_pet_id IS NOT NULL;
ALTER TABLE aura.patients DROP COLUMN IF EXISTS vm_domain;
DROP TABLE IF EXISTS aura.user_integrations;
-- +goose StatementEnd
