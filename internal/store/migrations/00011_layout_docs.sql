-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- The laid-out text block by block: each field of the template with its answer
-- and the transcript phrases behind it. NULL in rows made before; those are
-- made again when asked for. `text` stays for older apps.
ALTER TABLE template_texts ADD COLUMN doc jsonb;
ALTER TABLE recommendation_texts ADD COLUMN doc jsonb;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE aura.template_texts DROP COLUMN IF EXISTS doc;
ALTER TABLE aura.recommendation_texts DROP COLUMN IF EXISTS doc;
-- +goose StatementEnd
