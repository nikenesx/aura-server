-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- A clinic keeps several card templates, each with a short label ("Общий",
-- "Гастро"). The doctor picks one per appointment; the default one is offered
-- first. clinic_settings.card_template is kept for older apps and no longer read.
CREATE TABLE card_templates (
  id         uuid PRIMARY KEY DEFAULT uuidv7(),
  clinic_id  uuid NOT NULL REFERENCES clinics(id) ON DELETE CASCADE,
  label      text NOT NULL CHECK (char_length(label) BETWEEN 1 AND 60),
  body       text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 20000),
  is_default boolean NOT NULL DEFAULT false,
  updated_by uuid REFERENCES users(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX card_templates_clinic ON card_templates (clinic_id, created_at);
CREATE UNIQUE INDEX card_templates_one_default ON card_templates (clinic_id) WHERE is_default;

INSERT INTO card_templates (clinic_id, label, body, is_default, updated_by, created_at, updated_at)
SELECT clinic_id, 'Общий', card_template, true, updated_by, updated_at, updated_at
  FROM clinic_settings WHERE card_template <> '';

-- The template an appointment's final card is laid out by; NULL: the default one.
ALTER TABLE appointments ADD COLUMN card_template_id uuid REFERENCES card_templates(id) ON DELETE SET NULL;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    REVOKE ALL ON card_templates FROM aura_readonly;
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE aura.appointments DROP COLUMN IF EXISTS card_template_id;
DROP TABLE IF EXISTS aura.card_templates;
-- +goose StatementEnd
