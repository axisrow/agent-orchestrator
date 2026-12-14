-- +goose Up
ALTER TABLE app_settings ADD COLUMN codex_proxy_url TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE app_settings DROP COLUMN codex_proxy_url;
