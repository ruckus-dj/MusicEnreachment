CREATE TABLE artist_discography_checkpoint (
    owner_kind text NOT NULL CHECK (owner_kind IN ('operation', 'album')),
    owner_id uuid NOT NULL,
    provider_source_id uuid NOT NULL REFERENCES provider_source(id),
    configuration_identity text NOT NULL,
    artist_mbid uuid NOT NULL,
    release_total integer NOT NULL CHECK (release_total >= 0),
    next_offset integer NOT NULL CHECK (next_offset >= 0 AND next_offset <= release_total),
    release_keys jsonb NOT NULL CHECK (jsonb_typeof(release_keys) = 'array'),
    PRIMARY KEY (owner_kind, owner_id)
);
