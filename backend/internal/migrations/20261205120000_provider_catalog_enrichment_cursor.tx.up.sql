LOCK TABLE public.publication_automatic_album IN ACCESS EXCLUSIVE MODE;
--bun:split
LOCK TABLE public.artist_discography_checkpoint, public.provider_artist_discography_lease IN ACCESS EXCLUSIVE MODE;
--bun:split
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.publication_automatic_album WHERE discography_owner IS NOT NULL) THEN
        RAISE EXCEPTION 'finish pending automatic album discography before retiring its handoff format';
    END IF;
    IF EXISTS (SELECT 1 FROM public.artist_discography_checkpoint WHERE owner_kind NOT IN ('operation', 'inline'))
       OR EXISTS (SELECT 1 FROM public.provider_artist_discography_lease WHERE owner_kind NOT IN ('operation', 'inline')) THEN
        RAISE EXCEPTION 'finish incompatible artist discography owners before retiring album handoffs';
    END IF;
END $$;
--bun:split
ALTER TABLE public.artist_discography_checkpoint
    DROP CONSTRAINT artist_discography_checkpoint_owner_kind_check,
    ADD CONSTRAINT artist_discography_checkpoint_owner_kind_check CHECK (owner_kind IN ('operation', 'inline'));
ALTER TABLE public.provider_artist_discography_lease
    ADD CONSTRAINT provider_artist_discography_lease_owner_kind_check CHECK (owner_kind IN ('operation', 'inline'));
--bun:split
ALTER TABLE public.publication_automatic_album
    DROP CONSTRAINT publication_automatic_album_single_owner_check,
    DROP COLUMN discography_owner;
--bun:split
CREATE TABLE provider_musicbrainz_enrichment (
    provider_source_id uuid NOT NULL REFERENCES provider_source(id) ON DELETE CASCADE,
    configuration_identity text NOT NULL,
    predecessor_kind text NOT NULL CHECK (predecessor_kind IN ('discography', 'release')),
    predecessor_mbid uuid NOT NULL,
    content_revision bigint NOT NULL CHECK (content_revision > 0),
    next_offset integer NOT NULL DEFAULT 0 CHECK (next_offset >= 0),
    settled_at timestamptz,
    PRIMARY KEY (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid)
);

CREATE INDEX provider_musicbrainz_enrichment_pending_idx
    ON provider_musicbrainz_enrichment (provider_source_id, configuration_identity, predecessor_kind, predecessor_mbid)
    WHERE settled_at IS NULL;
