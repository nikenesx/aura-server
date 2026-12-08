-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- The clinic's own list of patients. A patient may be tied to a VetManager pet
-- (vm_pet_id), which is where the history from before Aura comes from.
CREATE TABLE patients (
  id         uuid PRIMARY KEY DEFAULT uuidv7(),
  clinic_id  uuid NOT NULL REFERENCES clinics(id) ON DELETE RESTRICT,
  name       text NOT NULL DEFAULT '',
  species    text NOT NULL DEFAULT '',
  breed      text NOT NULL DEFAULT '',
  sex        text NOT NULL DEFAULT '',
  birthday   date,
  owner_name text NOT NULL DEFAULT '',
  vm_pet_id  bigint,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX patients_vm_pet ON patients (clinic_id, vm_pet_id) WHERE vm_pet_id IS NOT NULL;
CREATE INDEX patients_name ON patients (clinic_id, lower(name));
CREATE INDEX patients_owner ON patients (clinic_id, lower(owner_name));

-- Which patient an appointment is about, and whether the doctor switched off
-- showing the model that patient's earlier appointments for this one.
ALTER TABLE appointments
  ADD COLUMN patient_id uuid REFERENCES patients(id) ON DELETE SET NULL,
  ADD COLUMN history_off boolean NOT NULL DEFAULT false;
CREATE INDEX appointments_patient ON appointments (patient_id, created_at DESC) WHERE patient_id IS NOT NULL;

-- The history the card and the review were made with, so that a doctor can see
-- what was taken into account and a regenerated card starts from the same facts.
ALTER TABLE appointment_content ADD COLUMN history jsonb;

-- Appointments linked to a VetManager patient become appointments of an Aura patient.
INSERT INTO patients (clinic_id, name, species, breed, sex, birthday, owner_name, vm_pet_id)
SELECT DISTINCT ON (a.clinic_id, a.vm_patient_id)
       a.clinic_id,
       COALESCE(c.patient->>'name', ''), COALESCE(c.patient->>'species', ''), COALESCE(c.patient->>'breed', ''),
       COALESCE(c.patient->>'sex', ''), NULLIF(c.patient->>'birthday', '')::date,
       COALESCE(c.patient->>'owner_name', ''), a.vm_patient_id
FROM appointments a JOIN appointment_content c ON c.appointment_id = a.id
WHERE a.vm_patient_id IS NOT NULL
ORDER BY a.clinic_id, a.vm_patient_id, a.created_at DESC;

UPDATE appointments a SET patient_id = p.id
FROM patients p
WHERE a.vm_patient_id IS NOT NULL AND p.clinic_id = a.clinic_id AND p.vm_pet_id = a.vm_patient_id;

-- The schedule and the visit links are gone.
DROP INDEX appointments_vm_admission;
ALTER TABLE appointments DROP COLUMN vm_admission_id, DROP COLUMN vm_patient_id;
DROP INDEX users_vm_user;
ALTER TABLE users DROP COLUMN vm_user_id;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE aura.users ADD COLUMN vm_user_id bigint;
CREATE UNIQUE INDEX users_vm_user ON aura.users (clinic_id, vm_user_id) WHERE vm_user_id IS NOT NULL;
ALTER TABLE aura.appointments ADD COLUMN vm_admission_id bigint, ADD COLUMN vm_patient_id bigint;
CREATE INDEX appointments_vm_admission ON aura.appointments (user_id, vm_admission_id) WHERE vm_admission_id IS NOT NULL;
UPDATE aura.appointments a SET vm_patient_id = p.vm_pet_id FROM aura.patients p WHERE a.patient_id = p.id;
ALTER TABLE aura.appointment_content DROP COLUMN IF EXISTS history;
DROP INDEX IF EXISTS aura.appointments_patient;
ALTER TABLE aura.appointments DROP COLUMN IF EXISTS patient_id, DROP COLUMN IF EXISTS history_off;
DROP TABLE IF EXISTS aura.patients;
-- +goose StatementEnd
