-- +goose Up
-- Existing heads have no historical usage snapshot. Do not backfill them
-- from the worker's current usage or attribute events to individual turns.
ALTER TABLE passport_head ADD COLUMN usage_json TEXT NOT NULL DEFAULT '[]';

-- +goose StatementBegin
CREATE TRIGGER passport_head_usage AFTER INSERT ON passport_head
WHEN NEW.usage_json = ''
BEGIN
    UPDATE passport_head SET usage_json = (
        SELECT json_group_array(json_object('provider', provider, 'model', model))
        FROM (
            SELECT DISTINCT u.billing_provider_id AS provider, u.model_id AS model
            FROM usage_bindings b JOIN model_usage_events u ON u.binding_id = b.id
            WHERE b.session_id = NEW.session_id
              AND u.billing_provider_source = 'observed'
              AND u.usage_measurement_kind = 'native_reported'
              AND trim(u.billing_provider_id) <> ''
            ORDER BY provider, model
        )
    ) WHERE rowid = NEW.rowid;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER passport_head_usage;
ALTER TABLE passport_head DROP COLUMN usage_json;
