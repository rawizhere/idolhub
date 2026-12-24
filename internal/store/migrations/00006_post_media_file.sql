-- +goose Up
ALTER TABLE post_media ADD COLUMN file TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE post_media DROP COLUMN file;
