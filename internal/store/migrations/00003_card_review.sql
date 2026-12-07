-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- An AI review of a finished card: what the doctor may have missed or got
-- wrong. It is asked for with a button, runs in the background like the card
-- itself, and is kept so its quality can be studied later.
CREATE TABLE card_reviews (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  appointment_id uuid NOT NULL REFERENCES appointments(id) ON DELETE CASCADE,
  clinic_id      uuid NOT NULL REFERENCES clinics(id) ON DELETE RESTRICT,
  requested_by   uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  status         text NOT NULL CHECK (status IN ('queued', 'running', 'done', 'failed')),
  progress       smallint NOT NULL DEFAULT 0,
  -- Hash of the card the review looked at: a different card makes it stale.
  card_hash      text NOT NULL,
  prompt_version text NOT NULL,
  model          text NOT NULL,
  -- full: transcript and card. card_only: the transcript did not fit the model.
  -- rules_only: the LLM was unavailable, only the built-in checks ran.
  mode           text NOT NULL DEFAULT 'full' CHECK (mode IN ('full', 'card_only', 'rules_only')),
  result         jsonb,
  error          text NOT NULL DEFAULT '',
  created_at     timestamptz NOT NULL DEFAULT now(),
  started_at     timestamptz,
  finished_at    timestamptz
);

CREATE INDEX card_reviews_work ON card_reviews (created_at) WHERE status = 'queued';
CREATE UNIQUE INDEX card_reviews_one_active ON card_reviews (appointment_id) WHERE status IN ('queued', 'running');
CREATE INDEX card_reviews_by_appointment ON card_reviews (appointment_id, created_at DESC);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS aura.card_reviews;
-- +goose StatementEnd
