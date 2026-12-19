-- 统一音乐库（S-01）：本地曲目索引档位与状态。
-- library_tier: lossless / mp3 / staging；library_state: organized / unorganized。
-- staging 已完成下载的 mp3 以 unorganized 进入检索索引，但默认 App 曲库/搜索视图不返回。
-- +goose Up
ALTER TABLE songs ADD COLUMN library_tier TEXT NOT NULL DEFAULT '';
ALTER TABLE songs ADD COLUMN library_state TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_songs_library_state ON songs(library_state, library_tier);

-- +goose Down
DROP INDEX IF EXISTS idx_songs_library_state;
ALTER TABLE songs DROP COLUMN library_state;
ALTER TABLE songs DROP COLUMN library_tier;
