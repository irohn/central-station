-- Playlists a person keeps in "My playlists". Only the link and what the list
-- shows are kept; the tracks are read again each time it is queued.
CREATE TABLE IF NOT EXISTS saved_playlists (
    id            uuid PRIMARY KEY,
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    provider      text NOT NULL,
    source_id     text NOT NULL,
    url           text NOT NULL,
    title         text NOT NULL,
    thumbnail_url text NOT NULL DEFAULT '',
    track_count   integer NOT NULL,
    created_at    timestamptz NOT NULL,
    UNIQUE (user_id, provider, source_id)
);
