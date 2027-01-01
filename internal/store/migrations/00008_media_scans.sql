-- +goose Up
CREATE TABLE media_scans (
    platform TEXT NOT NULL,
    username TEXT NOT NULL COLLATE NOCASE,
    data TEXT NOT NULL,
    PRIMARY KEY (platform, username)
);

-- +goose Down
DROP TABLE IF EXISTS media_scans;
