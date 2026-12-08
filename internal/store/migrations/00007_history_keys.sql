-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = aura;

-- Which earlier appointments the doctor ticked for this one, as "aura:<id>" and
-- "vm:<id>". NULL: the doctor was never asked (a recording made by an older
-- app), and the latest ones are used as before; an empty list: none.
ALTER TABLE appointments ADD COLUMN history_keys text[];
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE aura.appointments DROP COLUMN IF EXISTS history_keys;
-- +goose StatementEnd
