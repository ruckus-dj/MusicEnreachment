-- Position outcomes do not retain the old query hash.
DELETE FROM publication_first_lyrics_result;

ALTER TABLE publication_first_lyrics_result
    DROP CONSTRAINT publication_first_lyrics_result_pkey,
    ADD COLUMN lookup_key text NOT NULL CHECK (lookup_key ~ '^[0-9a-f]{64}$'),
    ADD PRIMARY KEY (position_id, lookup_key);
