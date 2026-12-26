-- +goose Up
DROP TRIGGER IF EXISTS posts_au;
DROP TRIGGER IF EXISTS posts_ad;
DROP TRIGGER IF EXISTS posts_ai;
DROP TABLE IF EXISTS posts_fts;
DROP INDEX IF EXISTS idx_posts_account;
DROP INDEX IF EXISTS idx_post_media_url;

-- +goose Down
CREATE INDEX idx_posts_account ON posts (platform, username);
CREATE INDEX idx_post_media_url ON post_media (url);

CREATE VIRTUAL TABLE posts_fts USING fts5(text, content='posts', content_rowid='id');

-- +goose StatementBegin
CREATE TRIGGER posts_ai AFTER INSERT ON posts BEGIN
    INSERT INTO posts_fts(rowid, text) VALUES (new.id, new.text);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER posts_ad AFTER DELETE ON posts BEGIN
    INSERT INTO posts_fts(posts_fts, rowid, text) VALUES ('delete', old.id, old.text);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER posts_au AFTER UPDATE ON posts BEGIN
    INSERT INTO posts_fts(posts_fts, rowid, text) VALUES ('delete', old.id, old.text);
    INSERT INTO posts_fts(rowid, text) VALUES (new.id, new.text);
END;
-- +goose StatementEnd

INSERT INTO posts_fts(posts_fts) VALUES ('rebuild');
