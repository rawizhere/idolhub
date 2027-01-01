-- +goose Up
CREATE TABLE tiktok_originals (
	video_id TEXT PRIMARY KEY,
	state    TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE tiktok_originals;
