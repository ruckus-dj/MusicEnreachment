-- Only the current configuration can dispatch pending intents. Retired
-- configuration cursors and completed cursors are disposable.
DO $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('musicbrainz-config'));
    IF EXISTS (
        SELECT 1 FROM provider_musicbrainz_enrichment intent
        JOIN app_setting setting ON setting.setting_name='musicbrainz_config_identity'
            AND setting.setting_value=intent.configuration_identity
        WHERE intent.settled_at IS NULL
    ) THEN
        RAISE EXCEPTION 'cannot discard pending MusicBrainz enrichment intents';
    END IF;
    IF to_regclass('public.river_job') IS NOT NULL THEN
        IF EXISTS (
            SELECT 1 FROM river_job WHERE kind IN ('musicbrainz_catalog_entity_v1', 'musicbrainz_catalog_scan_v1')
            AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
        ) THEN
            RAISE EXCEPTION 'cannot discard MusicBrainz enrichment while jobs are live';
        END IF;
    END IF;
END $$;
DROP TABLE provider_musicbrainz_enrichment;
--bun:split
ALTER TABLE public.artist_discography_checkpoint
    DROP CONSTRAINT artist_discography_checkpoint_owner_kind_check,
    ADD CONSTRAINT artist_discography_checkpoint_owner_kind_check CHECK (owner_kind IN ('operation', 'album', 'inline'));
ALTER TABLE public.provider_artist_discography_lease
    DROP CONSTRAINT provider_artist_discography_lease_owner_kind_check;
--bun:split
ALTER TABLE public.publication_automatic_album
    ADD COLUMN discography_owner uuid,
    ADD CONSTRAINT publication_automatic_album_single_owner_check
        CHECK (artwork_job_id IS NULL OR discography_owner IS NULL);
