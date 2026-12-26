-- +goose Up
ALTER TABLE pr ADD COLUMN description TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE pr DROP COLUMN description;
