-- +goose Up
ALTER TABLE accounts ADD COLUMN new_files TEXT NOT NULL DEFAULT '[]';
ALTER TABLE accounts ADD COLUMN unfinished_files TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE accounts DROP COLUMN unfinished_files;
ALTER TABLE accounts DROP COLUMN new_files;
