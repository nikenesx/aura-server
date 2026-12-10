-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- When the recording was made (the desktop reads it from the files), when the
-- worker started on it and when it was finished, done or failed. They feed the
-- admin dashboard: how long processing takes and how late doctors upload.
-- Rows from before this migration keep NULL.
ALTER TABLE appointments
  ADD COLUMN recorded_at           timestamptz,
  ADD COLUMN processing_started_at timestamptz,
  ADD COLUMN finished_at           timestamptz;

-- The desktop app's version and platform, sent with every request, so the
-- dashboard shows who is online and on which build.
ALTER TABLE sessions
  ADD COLUMN app_version text,
  ADD COLUMN platform    text;

-- The dashboard's activity feed and daily counts read across clinics by time.
CREATE INDEX appointments_created ON appointments (created_at DESC);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS aura.appointments_created;
ALTER TABLE aura.sessions DROP COLUMN IF EXISTS platform, DROP COLUMN IF EXISTS app_version;
ALTER TABLE aura.appointments DROP COLUMN IF EXISTS finished_at,
  DROP COLUMN IF EXISTS processing_started_at, DROP COLUMN IF EXISTS recorded_at;
-- +goose StatementEnd
