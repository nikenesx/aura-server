-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- The clinic's own template of the appointment card (as in VetManager): one for
-- the whole clinic, kept here so it survives a re-login and a new computer.
CREATE TABLE clinic_settings (
  clinic_id     uuid PRIMARY KEY REFERENCES clinics(id) ON DELETE CASCADE,
  card_template text NOT NULL DEFAULT '' CHECK (char_length(card_template) <= 20000),
  updated_by    uuid REFERENCES users(id) ON DELETE SET NULL,
  updated_at    timestamptz NOT NULL DEFAULT now()
);

-- The card laid out by the template, kept so copying twice does not ask the
-- model twice. hash covers the template and the card it was made from.
CREATE TABLE template_texts (
  appointment_id uuid PRIMARY KEY REFERENCES appointments(id) ON DELETE CASCADE,
  hash           text NOT NULL,
  text           text NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT now()
);

-- A doctor's name in two parts, so the doctor can change it. display_name stays
-- what the app shows: "last first".
ALTER TABLE users
  ADD COLUMN last_name  text NOT NULL DEFAULT '',
  ADD COLUMN first_name text NOT NULL DEFAULT '';
UPDATE users SET
  last_name  = split_part(btrim(display_name), ' ', 1),
  first_name = btrim(substr(btrim(display_name), length(split_part(btrim(display_name), ' ', 1)) + 1));

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    REVOKE ALL ON clinic_settings, template_texts FROM aura_readonly;
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE aura.users DROP COLUMN IF EXISTS first_name, DROP COLUMN IF EXISTS last_name;
DROP TABLE IF EXISTS aura.template_texts;
DROP TABLE IF EXISTS aura.clinic_settings;
-- +goose StatementEnd
