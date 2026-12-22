-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- One row per piece of work the GPU server did: a recording transcribed, a
-- card made (with its laying out by the clinic's templates) or a card reviewed.
-- The admin dashboard reads from them how loaded the server is and how many
-- appointments it could take: the worker does one piece of each kind at a time.
-- ready_at is when the work could have started, so started_at - ready_at is
-- the wait in the queue. Metadata only: no transcript, no card.
CREATE TABLE work_runs (
  id             bigserial   PRIMARY KEY,
  appointment_id uuid        NOT NULL,
  clinic_id      uuid        NOT NULL,
  stage          text        NOT NULL CHECK (stage IN ('transcribe', 'card', 'review')),
  ok             boolean     NOT NULL,
  audio_sec      float8      NOT NULL DEFAULT 0,
  phrases        integer     NOT NULL DEFAULT 0,
  layout_sec     float8      NOT NULL DEFAULT 0,
  ready_at       timestamptz NOT NULL,
  started_at     timestamptz NOT NULL,
  finished_at    timestamptz NOT NULL
);
CREATE INDEX work_runs_started ON work_runs (started_at DESC);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS aura.work_runs;
-- +goose StatementEnd
