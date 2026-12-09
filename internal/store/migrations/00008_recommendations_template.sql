-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- The clinic's template of the recommendations given to the owner: one for the
-- whole clinic, like the card template. Empty: our own card is given instead.
ALTER TABLE clinic_settings
  ADD COLUMN recommendations_template text NOT NULL DEFAULT ''
  CHECK (char_length(recommendations_template) <= 20000);

-- The recommendations laid out by that template, kept like template_texts.
CREATE TABLE recommendation_texts (
  appointment_id uuid PRIMARY KEY REFERENCES appointments(id) ON DELETE CASCADE,
  hash           text NOT NULL,
  text           text NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT now()
);

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    REVOKE ALL ON recommendation_texts FROM aura_readonly;
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS aura.recommendation_texts;
ALTER TABLE aura.clinic_settings DROP COLUMN IF EXISTS recommendations_template;
-- +goose StatementEnd
